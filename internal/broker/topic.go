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
	"sync/atomic"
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
	leases    map[string]lease
	maxGroups int
	closed    bool

	imu  sync.Mutex
	idem *idemCache

	options TopicOptions
	// more holds partitions after the first. The first partition is log.
	more []*commitlog.Log
	rr   uint64
	subs []Subscription
}

// Group is the position of a consumer group in a topic.
type Group struct {
	Name string
	// Offset is the next offset the group will read.
	Offset uint64
	// Lag is how many records the group still has to read.
	Lag uint64
	// Member, Epoch and LeaseExpires describe a lease that has not expired.
	// Epoch is zero when nobody holds the group.
	Member       string
	Epoch        uint64
	LeaseExpires time.Time
}

func (t *Topic) Name() string { return t.name }

func (t *Topic) eachLog(fn func(*commitlog.Log)) {
	fn(t.log)
	for _, l := range t.more {
		fn(l)
	}
}

// Log gives access to the records of the topic.
func (t *Topic) Log() *commitlog.Log { return t.log }

// Partitions is how many independent logs the topic has. One is the default.
func (t *Topic) Partitions() int { return 1 + len(t.more) }

// Partition returns one log of the topic. Partition 0 is Log.
func (t *Topic) Partition(i int) (*commitlog.Log, error) {
	if i == 0 {
		return t.log, nil
	}
	if i < 0 || i-1 >= len(t.more) {
		return nil, fmt.Errorf("%w: partition %d", ErrInvalidName, i)
	}
	return t.more[i-1], nil
}

// Options returns the topic's own retention, partition count and compaction.
func (t *Topic) Options() TopicOptions {
	o := t.options
	if o.Partitions <= 0 {
		o.Partitions = t.Partitions()
	}
	return o
}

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
		first, err = t.append(records, when)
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
	first, err = t.append(records, when)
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

// append stores the records on the partition their key selects. Records
// without a key take turns across the partitions. A topic with one partition
// always uses that one.
func (t *Topic) append(records []commitlog.Record, when commitlog.Condition) (uint64, error) {
	return t.appendPart(t.choosePartition(records), records, when)
}

// AppendPartition stores the records on one partition. Partitions are
// numbered from 0.
func (t *Topic) AppendPartition(part int, records []commitlog.Record, idempotencyKey string, fingerprint [32]byte, cond ...commitlog.Condition) (uint64, bool, error) {
	var when commitlog.Condition
	if len(cond) > 0 {
		when = cond[0]
	}
	if idempotencyKey != "" && t.idem.enabled() {
		return 0, false, fmt.Errorf("%w: an idempotency key applies to the topic, not one partition", ErrInvalidName)
	}
	first, err := t.appendPart(part, records, when)
	return first, false, err
}

func (t *Topic) appendPart(part int, records []commitlog.Record, when commitlog.Condition) (uint64, error) {
	l, err := t.Partition(part)
	if err != nil {
		return 0, err
	}
	return l.AppendWhen(records, when)
}

func (t *Topic) choosePartition(records []commitlog.Record) int {
	n := t.Partitions()
	if n <= 1 {
		return 0
	}
	key := ""
	same := true
	for i := range records {
		if i == 0 {
			key = records[i].Key
			continue
		}
		if records[i].Key != key {
			same = false
			break
		}
	}
	if same && key != "" {
		return int(hashKey(key) % uint64(n))
	}
	return int(atomic.AddUint64(&t.rr, 1) % uint64(n))
}

func hashKey(key string) uint64 {
	var h uint64 = 14695981039346656037
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= 1099511628211
	}
	return h
}

// Commit records that the group has read everything below offset.
func (t *Topic) Commit(group string, offset uint64) error {
	return t.CommitAs(group, offset, "", 0)
}

// CommitAs is Commit for a member that holds the group's lease. member and
// epoch are ignored when nobody holds the group. When somebody does, they
// have to match, so a member whose lease was taken cannot move the offset.
func (t *Topic) CommitAs(group string, offset uint64, member string, epoch uint64) error {
	if !groupNameRE.MatchString(group) {
		return fmt.Errorf("%w: a consumer group name has 1 to 100 characters: letters, digits, '.', '_' and '-'", ErrInvalidName)
	}
	t.gmu.Lock()
	defer t.gmu.Unlock()
	if t.closed {
		return ErrClosed
	}
	if err := t.checkLeaseLocked(group, member, epoch, t.now()); err != nil {
		return err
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

// Advance moves the group from from to to, and only when it is still at from.
// A group that has never committed is at the oldest readable offset.
func (t *Topic) Advance(group string, from, to uint64, member string, epoch uint64) error {
	if !groupNameRE.MatchString(group) {
		return fmt.Errorf("%w: a consumer group name has 1 to 100 characters: letters, digits, '.', '_' and '-'", ErrInvalidName)
	}
	t.gmu.Lock()
	defer t.gmu.Unlock()
	if t.closed {
		return ErrClosed
	}
	if err := t.checkLeaseLocked(group, member, epoch, t.now()); err != nil {
		return err
	}
	cur, ok := t.groups[group]
	if !ok {
		cur = t.log.LowestOffset()
	}
	if cur != from {
		return commitlog.ErrConditionNotMet
	}
	if to > t.log.NextOffset() {
		return ErrOffsetOutOfRange
	}
	existed := ok
	if !existed && len(t.groups) >= t.maxGroups {
		return ErrTooManyGroups
	}
	t.groups[group] = to
	if err := t.saveGroupsLocked(); err != nil {
		if existed {
			t.groups[group] = cur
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
	prev, hadLease := t.leases[group]
	delete(t.leases, group)
	if err := t.saveGroupsLocked(); err != nil {
		t.groups[group] = old
		if hadLease {
			t.leases[group] = prev
		}
		return err
	}
	return nil
}

// Group returns the position of one group.
func (t *Topic) Group(name string) (Group, bool) {
	t.gmu.Lock()
	offset, ok := t.groups[name]
	held, member, epoch, expires := t.heldLocked(name, t.now())
	t.gmu.Unlock()
	if !ok {
		return Group{}, false
	}
	g := t.groupInfo(name, offset, t.log.Stats())
	if held {
		g.Member, g.Epoch, g.LeaseExpires = member, epoch, expires
	}
	return g, true
}

// Groups lists the consumer groups by name.
func (t *Topic) Groups() []Group {
	t.gmu.Lock()
	type snap struct {
		offset  uint64
		held    bool
		member  string
		epoch   uint64
		expires time.Time
	}
	snaps := make(map[string]snap, len(t.groups))
	now := t.now()
	for name, offset := range t.groups {
		s := snap{offset: offset}
		s.held, s.member, s.epoch, s.expires = t.heldLocked(name, now)
		snaps[name] = s
	}
	t.gmu.Unlock()

	st := t.log.Stats()
	out := make([]Group, 0, len(snaps))
	for name, s := range snaps {
		g := t.groupInfo(name, s.offset, st)
		if s.held {
			g.Member, g.Epoch, g.LeaseExpires = s.member, s.epoch, s.expires
		}
		out = append(out, g)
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
	Groups map[string]uint64   `json:"groups"`
	Leases map[string]leaseDoc `json:"leases,omitempty"`
}

type leaseDoc struct {
	Member  string    `json:"member"`
	Epoch   uint64    `json:"epoch"`
	Expires time.Time `json:"expires"`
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
	if t.leases == nil {
		t.leases = make(map[string]lease)
	}
	for name, stored := range doc.Leases {
		t.leases[name] = lease{member: stored.Member, epoch: stored.Epoch, expires: stored.Expires}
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
	var leases map[string]leaseDoc
	if len(t.leases) > 0 {
		leases = make(map[string]leaseDoc, len(t.leases))
		for name, l := range t.leases {
			leases[name] = leaseDoc{Member: l.member, Epoch: l.epoch, Expires: l.expires}
		}
	}
	data, err := json.Marshal(groupsDoc{Groups: t.groups, Leases: leases})
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(t.dir, groupsFile), data)
}

// A lease is one member's exclusive right to read and commit a group.
// epoch grows each time the right passes to someone, including the same
// member after the previous lease expired, so a member that woke up late
// cannot commit over the one that replaced it.
const (
	defaultLeaseTTL = 30 * time.Second
	minLeaseTTL     = time.Second
	maxLeaseTTL     = 2 * time.Minute
)

type lease struct {
	member  string
	epoch   uint64
	expires time.Time
}

// Lease is a group's lease as a caller sees it. Offset is where the group
// will read next: the offset it committed, or the oldest record when it
// committed none.
type Lease struct {
	Group   string
	Member  string
	Epoch   uint64
	Offset  uint64
	Lag     uint64
	Expires time.Time
}

// AcquireLease gives member the group until ttl passes without a renewal.
// The same member can renew it, and keeps the epoch. Anyone else is refused
// with ErrLeaseHeld while the lease lasts. ttl zero means 30 seconds.
//
// The bool reports a renewal of a lease this member already held.
func (t *Topic) AcquireLease(group, member string, ttl time.Duration) (Lease, bool, error) {
	if !groupNameRE.MatchString(group) {
		return Lease{}, false, fmt.Errorf("%w: a consumer group name has 1 to 100 characters: letters, digits, '.', '_' and '-'", ErrInvalidName)
	}
	if !groupNameRE.MatchString(member) {
		return Lease{}, false, fmt.Errorf("%w: a member name has 1 to 100 characters: letters, digits, '.', '_' and '-'", ErrInvalidName)
	}
	if ttl == 0 {
		ttl = defaultLeaseTTL
	}
	if ttl < minLeaseTTL || ttl > maxLeaseTTL {
		return Lease{}, false, fmt.Errorf("%w: a lease lasts from %s to %s", ErrInvalidName, minLeaseTTL, maxLeaseTTL)
	}

	t.gmu.Lock()
	defer t.gmu.Unlock()
	if t.closed {
		return Lease{}, false, ErrClosed
	}
	now := t.now()
	cur, exists := t.leases[group]
	held := exists && now.Before(cur.expires)
	if held && cur.member != member {
		return Lease{}, false, ErrLeaseHeld
	}
	if !exists && len(t.leases) >= t.maxGroups {
		return Lease{}, false, ErrTooManyGroups
	}

	next := cur
	renewed := held
	if held {
		next.expires = now.Add(ttl)
	} else {
		next.member = member
		next.epoch = cur.epoch + 1
		if next.epoch == 0 {
			next.epoch = 1
		}
		next.expires = now.Add(ttl)
	}
	t.leases[group] = next
	if err := t.saveGroupsLocked(); err != nil {
		if exists {
			t.leases[group] = cur
		} else {
			delete(t.leases, group)
		}
		return Lease{}, false, err
	}
	return t.leaseViewLocked(group, next), renewed, nil
}

// ReleaseLease gives the group up. It does nothing when the lease already
// expired or this member does not hold it. The epoch is kept, so the next
// member gets a newer one.
func (t *Topic) ReleaseLease(group, member string, epoch uint64) error {
	t.gmu.Lock()
	defer t.gmu.Unlock()
	if t.closed {
		return ErrClosed
	}
	cur, exists := t.leases[group]
	if !exists || !t.now().Before(cur.expires) {
		return nil
	}
	if cur.member != member {
		return ErrLeaseHeld
	}
	if cur.epoch != epoch {
		return ErrStaleLease
	}
	// Keep the epoch and drop the expiry, so the next acquire moves on.
	released := cur
	released.expires = time.Time{}
	t.leases[group] = released
	if err := t.saveGroupsLocked(); err != nil {
		t.leases[group] = cur
		return err
	}
	return nil
}

// CheckLease reports whether member may use the group. With no live lease
// anyone may, which is how a group works until somebody takes one.
func (t *Topic) CheckLease(group, member string, epoch uint64) error {
	t.gmu.Lock()
	defer t.gmu.Unlock()
	if t.closed {
		return ErrClosed
	}
	return t.checkLeaseLocked(group, member, epoch, t.now())
}

func (t *Topic) checkLeaseLocked(group, member string, epoch uint64, now time.Time) error {
	cur, held := t.liveLeaseLocked(group, now)
	if !held {
		return nil
	}
	if member != cur.member {
		return ErrLeaseHeld
	}
	if epoch != cur.epoch {
		return ErrStaleLease
	}
	return nil
}

func (t *Topic) liveLeaseLocked(group string, now time.Time) (lease, bool) {
	cur, ok := t.leases[group]
	if !ok || !now.Before(cur.expires) {
		return lease{}, false
	}
	return cur, true
}

func (t *Topic) heldLocked(group string, now time.Time) (held bool, member string, epoch uint64, expires time.Time) {
	cur, ok := t.liveLeaseLocked(group, now)
	if !ok {
		return false, "", 0, time.Time{}
	}
	return true, cur.member, cur.epoch, cur.expires
}

func (t *Topic) leaseViewLocked(group string, cur lease) Lease {
	offset, committed := t.groups[group]
	st := t.log.Stats()
	if !committed {
		offset = st.LowestOffset
	}
	info := t.groupInfo(group, offset, st)
	return Lease{
		Group: group, Member: cur.member, Epoch: cur.epoch,
		Offset: info.Offset, Lag: info.Lag, Expires: cur.expires,
	}
}

func (t *Topic) close() error {
	t.gmu.Lock()
	t.closed = true
	t.gmu.Unlock()
	err := t.log.Close()
	for _, l := range t.more {
		err = errors.Join(err, l.Close())
	}
	return err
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
