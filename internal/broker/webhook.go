package broker

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"

	commitlog "github.com/stescobedo92/json_commit/internal/log"
)

// Subscription delivers new records of a topic to a URL.
type Subscription struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Offset uint64 `json:"offset"`
	// Failures counts deliveries in a row that did not succeed.
	Failures int    `json:"failures,omitempty"`
	Error    string `json:"error,omitempty"`
}

const subsFile = "subscriptions.json"

func (t *Topic) loadSubs() ([]Subscription, error) {
	if t.dir == "" {
		t.gmu.Lock()
		defer t.gmu.Unlock()
		out := append([]Subscription(nil), t.subs...)
		return out, nil
	}
	data, err := os.ReadFile(filepath.Join(t.dir, subsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Subscriptions []Subscription `json:"subscriptions"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	return doc.Subscriptions, nil
}

func (t *Topic) saveSubs(subs []Subscription) error {
	t.gmu.Lock()
	t.subs = append([]Subscription(nil), subs...)
	dir := t.dir
	t.gmu.Unlock()
	if dir == "" {
		return nil
	}
	data, err := json.Marshal(struct {
		Subscriptions []Subscription `json:"subscriptions"`
	}{subs})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, subsFile), data, 0o644)
}

// Subscribe registers a URL that receives each new record as JSON.
func (b *Broker) Subscribe(topicName, target string) (Subscription, error) {
	if target == "" {
		return Subscription{}, fmt.Errorf("%w: missing subscription url", ErrInvalidName)
	}
	t, err := b.Topic(topicName)
	if err != nil {
		return Subscription{}, err
	}
	subs, err := t.loadSubs()
	if err != nil {
		return Subscription{}, err
	}
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return Subscription{}, err
	}
	sub := Subscription{ID: hex.EncodeToString(id[:]), URL: target, Offset: t.Log().NextOffset()}
	subs = append(subs, sub)
	if err := t.saveSubs(subs); err != nil {
		return Subscription{}, err
	}
	return sub, nil
}

// Unsubscribe removes a subscription.
func (b *Broker) Unsubscribe(topicName, id string) error {
	t, err := b.Topic(topicName)
	if err != nil {
		return err
	}
	subs, err := t.loadSubs()
	if err != nil {
		return err
	}
	next := subs[:0]
	found := false
	for _, s := range subs {
		if s.ID == id {
			found = true
			continue
		}
		next = append(next, s)
	}
	if !found {
		return ErrGroupNotFound
	}
	return t.saveSubs(next)
}

// Subscriptions lists the subscriptions of a topic.
func (b *Broker) Subscriptions(topicName string) ([]Subscription, error) {
	t, err := b.Topic(topicName)
	if err != nil {
		return nil, err
	}
	return t.loadSubs()
}

// DeliverSubscriptions posts records that subscriptions have not received.
// A delivery that fails leaves the offset where it is and tries again later.
func (b *Broker) DeliverSubscriptions(client *http.Client) error {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	var errs []error
	for _, t := range b.Topics() {
		subs, err := t.loadSubs()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if len(subs) == 0 {
			continue
		}
		changed := false
		for i := range subs {
			if b.deliverOne(client, t, &subs[i]) {
				changed = true
			}
		}
		if changed {
			if err := t.saveSubs(subs); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (b *Broker) deliverOne(client *http.Client, t *Topic, sub *Subscription) bool {
	recs, next, err := t.Log().ReadRange(sub.Offset, 100, 1<<20)
	if err != nil || len(recs) == 0 {
		return false
	}
	body, err := json.Marshal(struct {
		Topic   string             `json:"topic"`
		Records []commitlog.Record `json:"records"`
	}{t.Name(), recs})
	if err != nil {
		sub.Failures++
		sub.Error = err.Error()
		return true
	}
	resp, err := client.Post(sub.URL, "application/json", bytes.NewReader(body))
	if err != nil {
		sub.Failures++
		sub.Error = err.Error()
		return true
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		sub.Failures++
		sub.Error = resp.Status
		return true
	}
	sub.Offset = next
	sub.Failures = 0
	sub.Error = ""
	return true
}
