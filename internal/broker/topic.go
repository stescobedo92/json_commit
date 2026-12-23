package broker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/stescobedo92/json_commit/internal/fsutil"
	commitlog "github.com/stescobedo92/json_commit/internal/log"
)

const (
	groupsFile = "consumers.json"
	idemFile   = "idempotency.json"
)

// Topic is a named log with the offsets committed by its consumer groups. It
// is safe for concurrent use.
type Topic struct {
	name string
	log  *commitlog.Log
	dir  string // empty for a topic in memory
	now  func() time.Time

	gmu       sync.Mutex
	groups    map[string]uint64
	maxGroups int
	closed    bool

	imu  sync.Mutex
	idem *idemCache
}

// Group is the position of a consumer group in a topic.
type Group struct {
	Name string
	// Offset is the next offset the group will read.
	Offset uint64
	// Lag is how many records the group still has to read.
	Lag uint64
}

func (t *Topic) Name() string { return t.name }

// Log gives access to the records of the topic.
func (t *Topic) Log() *commitlog.Log { return t.log }

// Produce appends the records as one batch and returns the offset of the
// first one. cond, when its fields are set, is checked as part of the
// append: the records are stored only when the log still matches it.
//
// With an idempotency key, a request is carried out once: repeating it with
// the same key and the same fingerprint, a hash of the request, appends
// nothing and returns the offset of the first time, with replayed set. The
// condition is not checked again on that repeat. Using the key for a
// different request fails with ErrIdempotencyMismatch.
func (t *Topic) Produce(records []commitlog.Record, idempotencyKey string, fingerprint [32]byte, cond ...commitlog.Condition) (first uint64, replayed bool, err error) {
	var when commitlog.Condition
	if len(cond) > 0 {
		when = cond[0]
	}
	if idempotencyKey == "" || !t.idem.enabled() {
		first, err = t.log.AppendWhen(records, when)
		return first, false, err
	}

	// Holding the lock while appending makes concurrent retries wait for the
	// first request instead of appending a second copy.
	t.imu.Lock()
	defer t.imu.Unlock()
	now := t.now()
	if e, ok := t.idem.get(idempotencyKey, now); ok {
		if e.fingerprint != fingerprint {
			return 0, false, ErrIdempotencyMismatch
		}
		return e.first, true, nil
	}
	first, err = t.log.AppendWhen(records, when)
	if err != nil {
		return 0, false, err
	}
	if err := t.idem.put(idempotencyKey, fingerprint, first, now); err != nil {
		// The record is stored and the key is remembered in this process, so
		// a retry is answered from memory. The error means it could not be
		// written next to the topic, and a restart would forget it.
		return first, false, err
	}
	return first, false, nil
}

// Commit records that the group has read everything below offset.
func (t *Topic) Commit(group string, offset uint64) error {
	if !groupNameRE.MatchString(group) {
		return fmt.Errorf("%w: a consumer group name has 1 to 100 characters: letters, digits, '.', '_' and '-'", ErrInvalidName)
	}
	t.gmu.Lock()
	defer t.gmu.Unlock()
	if t.closed {
		return ErrClosed
	}
	if offset > t.log.NextOffset() {
		return ErrOffsetOutOfRange
	}
	old, existed := t.groups[group]
	if !existed && len(t.groups) >= t.maxGroups {
		return ErrTooManyGroups
	}
	t.groups[group] = offset
	if err := t.saveGroupsLocked(); err != nil {
		if existed {
			t.groups[group] = old
		} else {
			delete(t.groups, group)
		}
		return err
	}
	return nil
}

// Committed returns the offset the group committed, if it committed one.
func (t *Topic) Committed(group string) (uint64, bool) {
	t.gmu.Lock()
	defer t.gmu.Unlock()
	offset, ok := t.groups[group]
	return offset, ok
}

// DeleteGroup forgets the offset of a group.
func (t *Topic) DeleteGroup(group string) error {
	t.gmu.Lock()
	defer t.gmu.Unlock()
	if t.closed {
		return ErrClosed
	}
	old, ok := t.groups[group]
	if !ok {
		return ErrGroupNotFound
	}
	delete(t.groups, group)
	if err := t.saveGroupsLocked(); err != nil {
		t.groups[group] = old
		return err
	}
	return nil
}

// Group returns the position of one group.
func (t *Topic) Group(name string) (Group, bool) {
	offset, ok := t.Committed(name)
	if !ok {
		return Group{}, false
	}
	return t.groupInfo(name, offset, t.log.Stats()), true
}

// Groups lists the consumer groups by name.
func (t *Topic) Groups() []Group {
	t.gmu.Lock()
	offsets := make(map[string]uint64, len(t.groups))
	for name, offset := range t.groups {
		offsets[name] = offset
	}
	t.gmu.Unlock()

	st := t.log.Stats()
	out := make([]Group, 0, len(offsets))
	for name, offset := range offsets {
		out = append(out, t.groupInfo(name, offset, st))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (t *Topic) groupInfo(name string, offset uint64, st commitlog.Stats) Group {
	g := Group{Name: name, Offset: offset}
	// Records below the lowest offset are gone: the group cannot read them.
	if position := max(offset, st.LowestOffset); position < st.NextOffset {
		g.Lag = st.NextOffset - position
	}
	return g
}

type groupsDoc struct {
	Groups map[string]uint64 `json:"groups"`
}

func (t *Topic) loadGroups() error {
	if t.dir == "" {
		return nil
	}
	path := filepath.Join(t.dir, groupsFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var doc groupsDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	// An offset past the end of the log means that the newest records were
	// lost, which can happen when appends are not synced. Left as it is, the
	// group would skip the records that take those offsets from now on.
	next, corrected := t.log.NextOffset(), false
	for name, offset := range doc.Groups {
		if offset > next {
			offset, corrected = next, true
		}
		t.groups[name] = offset
	}
	if corrected {
		return t.saveGroupsLocked()
	}
	return nil
}

func (t *Topic) saveGroupsLocked() error {
	if t.dir == "" {
		return nil
	}
	data, err := json.Marshal(groupsDoc{Groups: t.groups})
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(t.dir, groupsFile), data)
}

func (t *Topic) close() error {
	t.gmu.Lock()
	t.closed = true
	t.gmu.Unlock()
	return t.log.Close()
}

// idemCache remembers the idempotency keys of one topic for a while. Keys
// are stored in the order they arrive, which is also the order they expire.
// On disk they live in idempotency.json, so a restart within the TTL still
// answers a retry with the first offset.
type idemCache struct {
	ttl     time.Duration
	max     int
	dir     string
	entries map[string]idemEntry
	queue   []idemSlot
	seq     uint64
}

type idemEntry struct {
	fingerprint [32]byte
	first       uint64
	expires     time.Time
	seq         uint64
}

// idemSlot is the place of a key in the queue. A key that is stored again
// after it expired gets a new slot; seq tells the new slot from the old one.
type idemSlot struct {
	key string
	seq uint64
}

func newIdemCache(ttl time.Duration, max int, dir string) *idemCache {
	return &idemCache{ttl: ttl, max: max, dir: dir, entries: make(map[string]idemEntry)}
}

func (c *idemCache) enabled() bool { return c.ttl > 0 }

func (c *idemCache) get(key string, now time.Time) (idemEntry, bool) {
	e, ok := c.entries[key]
	if !ok || !now.Before(e.expires) {
		return idemEntry{}, false
	}
	return e, true
}

func (c *idemCache) put(key string, fingerprint [32]byte, first uint64, now time.Time) error {
	c.remember(key, fingerprint, first, now.Add(c.ttl), now)
	return c.save(now)
}

// remember stores a key that expires at expires. now decides which older
// keys are already due to be dropped.
func (c *idemCache) remember(key string, fingerprint [32]byte, first uint64, expires, now time.Time) {
	delete(c.entries, key) // an expired entry for the same key, if any
	// Make room: drop what expired, and the oldest keys when the cache is full.
	for len(c.queue) > 0 {
		slot := c.queue[0]
		e, ok := c.entries[slot.key]
		live := ok && e.seq == slot.seq
		if live && now.Before(e.expires) && len(c.entries) < c.max {
			break
		}
		if live {
			delete(c.entries, slot.key)
		}
		c.queue = c.queue[1:]
	}
	c.seq++
	c.entries[key] = idemEntry{fingerprint: fingerprint, first: first, expires: expires, seq: c.seq}
	c.queue = append(c.queue, idemSlot{key: key, seq: c.seq})
}

type idemDoc struct {
	Entries []idemStored `json:"entries"`
}

type idemStored struct {
	Key         string    `json:"key"`
	Fingerprint string    `json:"fingerprint"`
	First       uint64    `json:"first"`
	Expires     time.Time `json:"expires"`
}

func (c *idemCache) load(now time.Time) error {
	if c.dir == "" || !c.enabled() {
		return nil
	}
	path := filepath.Join(c.dir, idemFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var doc idemDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for _, stored := range doc.Entries {
		if !now.Before(stored.Expires) {
			continue
		}
		raw, err := hex.DecodeString(stored.Fingerprint)
		if err != nil || len(raw) != sha256.Size {
			return fmt.Errorf("%s: the fingerprint of %q is not valid", path, stored.Key)
		}
		var fingerprint [sha256.Size]byte
		copy(fingerprint[:], raw)
		c.remember(stored.Key, fingerprint, stored.First, stored.Expires, now)
	}
	return nil
}

func (c *idemCache) save(now time.Time) error {
	if c.dir == "" {
		return nil
	}
	doc := idemDoc{}
	for _, slot := range c.queue {
		e, ok := c.entries[slot.key]
		if !ok || e.seq != slot.seq || !now.Before(e.expires) {
			continue
		}
		doc.Entries = append(doc.Entries, idemStored{
			Key:         slot.key,
			Fingerprint: hex.EncodeToString(e.fingerprint[:]),
			First:       e.first,
			Expires:     e.expires,
		})
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(c.dir, idemFile), data)
}
