// Package broker manages the topics of the service. A topic is a named log
// with the offsets its consumer groups have committed.
package broker

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/stescobedo92/json_commit/internal/fsutil"
	commitlog "github.com/stescobedo92/json_commit/internal/log"
)

// DefaultTopic is the topic used when a request names none. It always exists.
const DefaultTopic = "default"

const (
	lockFileName  = "LOCK"
	topicsDir     = "topics"
	topicPrefix   = "topic-" // keeps names such as "con" legal as Windows directories
	deletedPrefix = "deleted-"
)

var (
	ErrDataDirInUse        = errors.New("the data directory is in use by another server")
	ErrTopicNotFound       = errors.New("topic not found")
	ErrTopicExists         = errors.New("topic already exists")
	ErrTooManyTopics       = errors.New("too many topics")
	ErrDefaultTopic        = errors.New("the default topic cannot be deleted")
	ErrInvalidName         = errors.New("invalid name")
	ErrGroupNotFound       = errors.New("consumer group not found")
	ErrTooManyGroups       = errors.New("too many consumer groups in the topic")
	ErrOffsetOutOfRange    = errors.New("offset is past the end of the log")
	ErrIdempotencyMismatch = errors.New("idempotency key was already used for a different request")
	// ErrLeaseHeld means another member still holds the group's lease.
	ErrLeaseHeld = errors.New("consumer group is held by another member")
	// ErrStaleLease means the member's lease was replaced or renewed under a new epoch.
	ErrStaleLease = errors.New("consumer lease is out of date")
	// ErrNothingToNack means the group has already read every record.
	ErrNothingToNack = errors.New("the consumer group has no record to reject")
	// ErrClosed is returned once the broker is closed or the topic deleted.
	ErrClosed = commitlog.ErrClosed
)

// Topic names become directory names, so they are lowercase: that keeps two
// topics from sharing a directory on a file system that ignores case.
var (
	topicNameRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9._-]{0,98}[a-z0-9])?$`)
	groupNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

type Config struct {
	// DataDir is where the topics are stored. When it is empty they live in
	// memory and are lost when the process ends.
	DataDir string
	// Log configures the log of every topic. Its Dir field is ignored.
	Log commitlog.Config
	// SyncInterval is how often the logs are written to stable storage when
	// Log.SyncOnAppend is off. Zero leaves it to the operating system.
	SyncInterval time.Duration
	// RetentionInterval is how often records older than Log.Retention.MaxAge
	// are looked for. Zero means 30 seconds.
	RetentionInterval time.Duration
	// AutoCreateTopics creates a topic the first time something is written
	// to it.
	AutoCreateTopics bool
	// MaxTopics limits the number of topics. Zero means 1000.
	MaxTopics int
	// MaxGroupsPerTopic limits the consumer groups of a topic. Zero means
	// 1000.
	MaxGroupsPerTopic int
	// IdempotencyTTL is how long an idempotency key is remembered. Zero
	// turns idempotent writes off.
	IdempotencyTTL time.Duration
	// IdempotencyKeys is how many keys each topic remembers. Zero means
	// 10000.
	IdempotencyKeys int
	// Logger receives the warnings of the broker and its logs. Nil discards
	// them.
	Logger *slog.Logger
}

// Broker owns the topics. It is safe for concurrent use.
type Broker struct {
	cfg Config

	mu     sync.RWMutex
	topics map[string]*Topic
	closed bool

	// lock keeps other processes away from the data directory.
	lock io.Closer

	stop chan struct{}
	wg   sync.WaitGroup
}

// Open loads the topics stored in cfg.DataDir and makes sure the default
// topic exists.
func Open(cfg Config) (*Broker, error) {
	if cfg.MaxTopics <= 0 {
		cfg.MaxTopics = 1000
	}
	if cfg.MaxGroupsPerTopic <= 0 {
		cfg.MaxGroupsPerTopic = 1000
	}
	if cfg.IdempotencyKeys <= 0 {
		cfg.IdempotencyKeys = 10000
	}
	if cfg.RetentionInterval <= 0 {
		cfg.RetentionInterval = 30 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Log.Now == nil {
		cfg.Log.Now = time.Now
	}
	if cfg.Log.Logger == nil {
		cfg.Log.Logger = cfg.Logger
	}

	b := &Broker{cfg: cfg, topics: make(map[string]*Topic), stop: make(chan struct{})}
	if err := b.lockDataDir(); err != nil {
		return nil, err
	}
	if err := b.load(); err != nil {
		b.closeTopics()
		return nil, err
	}
	if _, ok := b.topics[DefaultTopic]; !ok {
		if _, err := b.openTopic(DefaultTopic); err != nil {
			b.closeTopics()
			return nil, err
		}
	}

	syncs := cfg.DataDir != "" && !cfg.Log.SyncOnAppend && cfg.SyncInterval > 0
	b.wg.Add(1)
	go b.maintain(syncs)
	return b, nil
}

// lockDataDir makes this process the only one that uses the data directory.
// Two servers on the same files would overwrite each other's records, and
// the second one would cut off whatever the first was writing when it looked.
func (b *Broker) lockDataDir() error {
	if b.cfg.DataDir == "" {
		return nil
	}
	if err := os.MkdirAll(b.cfg.DataDir, 0o755); err != nil {
		return err
	}
	lock, err := fsutil.Lock(filepath.Join(b.cfg.DataDir, lockFileName))
	if errors.Is(err, fsutil.ErrLocked) {
		return fmt.Errorf("%w: %s", ErrDataDirInUse, b.cfg.DataDir)
	}
	if err != nil {
		return err
	}
	b.lock = lock
	return nil
}

func (b *Broker) load() error {
	if b.cfg.DataDir == "" {
		return nil
	}
	root := filepath.Join(b.cfg.DataDir, topicsDir)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		switch {
		case !e.IsDir():
		case strings.HasPrefix(name, deletedPrefix):
			// A topic was being deleted when the process stopped.
			if err := os.RemoveAll(filepath.Join(root, name)); err != nil {
				b.cfg.Logger.Warn("could not remove what is left of a deleted topic", "dir", name, "error", err)
			}
		case strings.HasPrefix(name, topicPrefix):
			topic := strings.TrimPrefix(name, topicPrefix)
			if !topicNameRE.MatchString(topic) {
				b.cfg.Logger.Warn("ignoring a directory that is not a topic", "dir", name)
				continue
			}
			if _, err := b.openTopic(topic); err != nil {
				return fmt.Errorf("open topic %q: %w", topic, err)
			}
		}
	}
	return nil
}

func (b *Broker) topicDir(name string) string {
	if b.cfg.DataDir == "" {
		return ""
	}
	return filepath.Join(b.cfg.DataDir, topicsDir, topicPrefix+name)
}

// openTopic opens or creates the topic and registers it. The caller holds
// b.mu, or is the only one that knows about b.
func (b *Broker) openTopic(name string) (*Topic, error) {
	logCfg := b.cfg.Log
	logCfg.Dir = b.topicDir(name)
	l, err := commitlog.NewLog(logCfg)
	if err != nil {
		return nil, err
	}
	t := &Topic{
		name:   name,
		log:    l,
		dir:    logCfg.Dir,
		now:    b.cfg.Log.Now,
		groups: make(map[string]uint64),
		leases: make(map[string]lease),
		// Every commit rewrites the file with all the groups, so their
		// number has to stay small.
		maxGroups: b.cfg.MaxGroupsPerTopic,
		idem:      newIdemCache(b.cfg.IdempotencyTTL, b.cfg.IdempotencyKeys, logCfg.Dir),
	}
	if err := t.loadGroups(); err != nil {
		l.Close()
		return nil, err
	}
	if err := t.idem.load(t.now()); err != nil {
		l.Close()
		return nil, err
	}
	if err := t.finishOpen(logCfg); err != nil {
		t.close()
		return nil, err
	}
	b.topics[name] = t
	return t, nil
}

func (t *Topic) finishOpen(base commitlog.Config) error {
	o, err := t.loadOptions()
	if err != nil {
		return err
	}
	if retentionActive(o.Retention) {
		t.log.SetRetention(o.Retention)
	}
	return t.openPartitions(base, o.Partitions)
}

func (t *Topic) openPartitions(base commitlog.Config, n int) error {
	if n <= 1 {
		return nil
	}
	if n > 64 {
		return fmt.Errorf("%w: a topic has at most 64 partitions", ErrInvalidName)
	}
	for i := 1; i < n; i++ {
		cfg := base
		if t.dir == "" {
			cfg.Dir = ""
		} else {
			cfg.Dir = filepath.Join(t.dir, fmt.Sprintf("p%d", i))
		}
		if retentionActive(t.options.Retention) {
			cfg.Retention = t.options.Retention
		}
		l, err := commitlog.NewLog(cfg)
		if err != nil {
			return err
		}
		t.more = append(t.more, l)
	}
	return nil
}

func (b *Broker) maintain(syncs bool) {
	defer b.wg.Done()
	var syncC, retainC <-chan time.Time
	if syncs {
		t := time.NewTicker(b.cfg.SyncInterval)
		defer t.Stop()
		syncC = t.C
	}
	retain := time.NewTicker(b.cfg.RetentionInterval)
	defer retain.Stop()
	retainC = retain.C
	for {
		select {
		case <-b.stop:
			return
		case <-syncC:
			for _, t := range b.Topics() {
				t.eachLog(func(l *commitlog.Log) {
					if err := l.Sync(); err != nil {
						b.cfg.Logger.Error("could not sync a topic to disk", "topic", t.name, "error", err)
					}
				})
			}
		case <-retainC:
			for _, t := range b.Topics() {
				t.eachLog(func(l *commitlog.Log) { l.EnforceRetention() })
				if err := b.DeliverSubscriptions(nil); err != nil {
					b.cfg.Logger.Error("could not deliver a subscription", "error", err)
				}
				if t.options.Compact {
					if _, err := t.log.Compact(); err != nil {
						b.cfg.Logger.Error("could not compact a topic", "topic", t.name, "error", err)
					}
					for _, l := range t.more {
						if _, err := l.Compact(); err != nil {
							b.cfg.Logger.Error("could not compact a topic", "topic", t.name, "error", err)
						}
					}
				}
			}
		}
	}
}

// Topic returns an existing topic. An empty name means the default topic.
func (b *Broker) Topic(name string) (*Topic, error) {
	if name == "" {
		name = DefaultTopic
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return nil, ErrClosed
	}
	t, ok := b.topics[name]
	if !ok {
		return nil, ErrTopicNotFound
	}
	return t, nil
}

// TopicForWrite returns the topic, creating it when it does not exist and
// the broker creates topics on demand.
func (b *Broker) TopicForWrite(name string) (*Topic, error) {
	t, err := b.Topic(name)
	if !errors.Is(err, ErrTopicNotFound) || !b.cfg.AutoCreateTopics {
		return t, err
	}
	t, err = b.CreateTopic(name)
	if errors.Is(err, ErrTopicExists) { // another request created it first
		return b.Topic(name)
	}
	return t, err
}

func (b *Broker) CreateTopic(name string) (*Topic, error) {
	return b.CreateTopicWith(name, TopicOptions{})
}

// CreateTopicWith creates a topic and stores opt next to it. A zero
// Partitions means one partition.
func (b *Broker) CreateTopicWith(name string, opt TopicOptions) (*Topic, error) {
	if !topicNameRE.MatchString(name) {
		return nil, fmt.Errorf("%w: a topic name has 1 to 100 characters: lowercase letters, digits, '.', '_' and '-', and it starts and ends with a letter or a digit", ErrInvalidName)
	}
	if opt.Partitions < 0 || opt.Partitions > 64 {
		return nil, fmt.Errorf("%w: a topic has at most 64 partitions", ErrInvalidName)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, ErrClosed
	}
	if _, ok := b.topics[name]; ok {
		return nil, ErrTopicExists
	}
	if len(b.topics) >= b.cfg.MaxTopics {
		return nil, ErrTooManyTopics
	}
	t, err := b.openTopic(name)
	if err != nil {
		return nil, err
	}
	if opt == (TopicOptions{}) {
		return t, nil
	}
	if err := t.saveOptions(opt); err != nil {
		return nil, err
	}
	if retentionActive(opt.Retention) {
		t.log.SetRetention(opt.Retention)
		for _, l := range t.more {
			l.SetRetention(opt.Retention)
		}
	}
	if opt.Partitions > t.Partitions() {
		if err := t.openPartitions(b.cfg.Log, opt.Partitions); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// DeleteTopic removes a topic and everything stored in it.
func (b *Broker) DeleteTopic(name string) error {
	if name == "" || name == DefaultTopic {
		return ErrDefaultTopic
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return ErrClosed
	}
	t, ok := b.topics[name]
	if !ok {
		b.mu.Unlock()
		return ErrTopicNotFound
	}
	delete(b.topics, name)
	err := t.close()
	// The directory is moved aside while the lock is held, so that a topic
	// with the same name can be created again right away. Deleting what is
	// in it can then take its time.
	aside := ""
	if t.dir != "" {
		renamed := filepath.Join(filepath.Dir(t.dir), fmt.Sprintf("%s%s-%d", deletedPrefix, name, time.Now().UnixNano()))
		if rerr := os.Rename(t.dir, renamed); rerr == nil {
			aside = renamed
		} else {
			// It could not be moved, which happens on Windows when another
			// program has one of its files open. Delete it in place, still
			// under the lock: a new topic with this name must not be given
			// a directory that is being emptied.
			err = errors.Join(err, os.RemoveAll(t.dir))
		}
	}
	b.mu.Unlock()

	if aside != "" {
		err = errors.Join(err, os.RemoveAll(aside))
	}
	return err
}

// Topics lists the topics by name.
func (b *Broker) Topics() []*Topic {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]*Topic, 0, len(b.topics))
	for _, t := range b.topics {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// Close stops the background work and closes every topic.
func (b *Broker) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.mu.Unlock()

	close(b.stop)
	b.wg.Wait()
	return b.closeTopics()
}

// closeTopics closes every topic and then lets go of the data directory.
func (b *Broker) closeTopics() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	var errs []error
	for _, t := range b.topics {
		errs = append(errs, t.close())
	}
	if b.lock != nil {
		errs = append(errs, b.lock.Close())
		b.lock = nil
	}
	return errors.Join(errs...)
}
