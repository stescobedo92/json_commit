package broker

import (
	"fmt"
	"strconv"
	"strings"

	commitlog "github.com/stescobedo92/json_commit/internal/log"
)

// Nack copies the next record of the group into the topic's dead-letter
// topic, named "<topic>.dlq", and advances the group past that record.
// reason is stored on the copy when it is not empty.
func (b *Broker) Nack(topicName, group, member string, epoch uint64, reason string) (uint64, error) {
	if strings.HasSuffix(topicName, ".dlq") {
		return 0, fmt.Errorf("%w: a dead-letter topic has no dead-letter topic of its own", ErrInvalidName)
	}
	src, err := b.Topic(topicName)
	if err != nil {
		return 0, err
	}
	if err := src.CheckLease(group, member, epoch); err != nil {
		return 0, err
	}
	from, ok := src.Committed(group)
	if !ok {
		from = src.Log().LowestOffset()
	}
	if from >= src.Log().NextOffset() {
		return 0, ErrNothingToNack
	}
	rec, err := src.Log().Read(from)
	if err != nil {
		return 0, err
	}
	dlqName := topicName + ".dlq"
	if !topicNameRE.MatchString(dlqName) {
		return 0, fmt.Errorf("%w: %q is too long to have a dead-letter topic", ErrInvalidName, topicName)
	}
	dst, err := b.TopicForWrite(dlqName)
	if err != nil {
		return 0, err
	}
	headers := make(map[string]string, len(rec.Headers)+4)
	for k, v := range rec.Headers {
		headers[k] = v
	}
	headers["json_commit.dlq.topic"] = topicName
	headers["json_commit.dlq.offset"] = strconv.FormatUint(rec.Offset, 10)
	headers["json_commit.dlq.group"] = group
	if reason != "" {
		headers["json_commit.dlq.reason"] = reason
	}
	copyRec := commitlog.Record{Key: rec.Key, Headers: headers, Value: append([]byte(nil), rec.Value...)}
	dlqOffset, _, err := dst.Produce([]commitlog.Record{copyRec}, "", [32]byte{})
	if err != nil {
		return 0, err
	}
	if err := src.Advance(group, from, from+1, member, epoch); err != nil {
		return 0, err
	}
	return dlqOffset, nil
}
