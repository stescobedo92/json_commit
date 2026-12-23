package broker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	commitlog "github.com/stescobedo92/json_commit/internal/log"
)

// TopicOptions is how a topic differs from the broker defaults.
type TopicOptions struct {
	Retention  commitlog.Retention
	Partitions int
	// Compact keeps only the newest record of each key. The broker runs it
	// on its maintenance interval when this is set.
	Compact bool
}

type topicConfig struct {
	RetentionRecords uint64 `json:"retention_records,omitempty"`
	RetentionBytes   int64  `json:"retention_bytes,omitempty"`
	RetentionAge     int64  `json:"retention_age_ns,omitempty"`
	Partitions       int    `json:"partitions,omitempty"`
	Compact          bool   `json:"compact,omitempty"`
}

func (o TopicOptions) config() topicConfig {
	n := o.Partitions
	if n <= 0 {
		n = 1
	}
	return topicConfig{
		RetentionRecords: o.Retention.MaxRecords,
		RetentionBytes:   o.Retention.MaxBytes,
		RetentionAge:     int64(o.Retention.MaxAge),
		Partitions:       n,
		Compact:          o.Compact,
	}
}

func (c topicConfig) options() TopicOptions {
	n := c.Partitions
	if n <= 0 {
		n = 1
	}
	return TopicOptions{
		Retention: commitlog.Retention{
			MaxRecords: c.RetentionRecords,
			MaxBytes:   c.RetentionBytes,
			MaxAge:     time.Duration(c.RetentionAge),
		},
		Partitions: n,
		Compact:    c.Compact,
	}
}

const topicConfigFile = "config.json"

func (t *Topic) saveOptions(o TopicOptions) error {
	if t.dir == "" {
		t.options = o
		return nil
	}
	data, err := json.Marshal(o.config())
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(t.dir, topicConfigFile), data, 0o644); err != nil {
		return err
	}
	t.options = o
	return nil
}

func (t *Topic) loadOptions() (TopicOptions, error) {
	if t.dir == "" {
		return t.options, nil
	}
	data, err := os.ReadFile(filepath.Join(t.dir, topicConfigFile))
	if errors.Is(err, fs.ErrNotExist) {
		return TopicOptions{Partitions: 1}, nil
	}
	if err != nil {
		return TopicOptions{}, err
	}
	var cfg topicConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return TopicOptions{}, fmt.Errorf("%s: %w", topicConfigFile, err)
	}
	o := cfg.options()
	t.options = o
	return o, nil
}

func retentionActive(r commitlog.Retention) bool {
	return r.MaxRecords > 0 || r.MaxBytes > 0 || r.MaxAge > 0
}
