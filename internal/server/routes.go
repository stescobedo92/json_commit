package server

import "net/http"

const (
	topicPrefix = "/topics/{topic}"
	healthPath  = "/healthz"
	readyPath   = "/readyz"
	metricsPath = "/metrics"
	streamPath  = "/records/stream"
	specPath    = "/openapi.json"
)

// route is one endpoint: how it is served and how it is documented. The
// router and the OpenAPI document are both built from the same list, so they
// cannot disagree.
type route struct {
	method string
	path   string
	// scoped routes work on a topic. They are served twice: at path, for the
	// default topic, and at /topics/{topic} + path.
	scoped  bool
	handler http.HandlerFunc
	doc     opDoc
}

type opDoc struct {
	id      string
	tag     string
	summary string
	desc    string
	params  []paramDoc // query and header parameters; path parameters come from the path
	body    *bodyDoc
	ok      respDoc
	errors  []int // statuses, besides the common ones, the operation answers with
	open    bool  // needs no API key
}

type paramDoc struct {
	name string
	in   string // "query" or "header"
	typ  string // "string" or "integer"
	desc string
}

type bodyDoc struct {
	schema      string // name of a schema, for JSON
	contentType string // for anything else
	desc        string
}

type respDoc struct {
	status      int
	desc        string
	schema      string
	contentType string
}

var (
	paramFrom = paramDoc{"from", "query", "string",
		`Where to start: an offset, "earliest" or "latest". An offset below the lowest one starts at the lowest, and one past the end starts at the end.`}
	paramSince = paramDoc{"since", "query", "string",
		"Start at the first record with this timestamp or a later one, for example 2026-01-02T15:04:05Z. Ignored when from is given."}
	paramGroup = paramDoc{"group", "query", "string",
		"Start at the offset this consumer group committed, or at the earliest record if it committed none. Ignored when from or since is given."}
	paramLimit = paramDoc{"limit", "query", "integer",
		"Maximum number of records to return, from 1 to 1000. The default is 100."}
	paramMember = paramDoc{"member", "query", "string",
		"Member that holds the group's lease. Required, with epoch, when the group has a live lease."}
	paramEpoch = paramDoc{"epoch", "query", "integer",
		"Epoch of the lease returned when it was acquired. A renewal keeps the epoch; a new holder gets the next one."}
	paramWait = paramDoc{"wait", "query", "string",
		`When there is nothing to return, wait up to this long for new records: a duration such as "30s", or a number of seconds. The longest wait is 60 seconds.`}
	paramIdempotencyKey = paramDoc{"Idempotency-Key", "header", "string",
		"Makes the request safe to retry: a second request with the same key and the same body appends nothing and returns the offsets of the first, with status 200 and the header Idempotent-Replayed: true. Keys are stored with the topic until they expire, including across a restart. A crash in the moment after the record is stored can still lose the key."}
)

func (s *Server) routes() []route {
	return []route{
		{method: "POST", path: "/records", scoped: true, handler: s.handleProduce, doc: opDoc{
			id: "produceRecord", tag: "records", summary: "Append a record",
			desc:   "Adds a record to the end of the topic. The value is Base64. The server assigns the offset and the timestamp.",
			params: []paramDoc{paramIdempotencyKey},
			body:   &bodyDoc{schema: "ProduceRequest"},
			ok:     respDoc{status: 201, desc: "The record was appended.", schema: "ProduceResponse"},
			errors: []int{400, 404, 409, 413, 422},
		}},
		{method: "POST", path: "/records/batch", scoped: true, handler: s.handleProduceBatch, doc: opDoc{
			id: "produceBatch", tag: "records", summary: "Append several records at once",
			desc:   "Appends the records in order, with consecutive offsets and nothing in between. Either all of them are stored or none is.",
			params: []paramDoc{paramIdempotencyKey},
			body:   &bodyDoc{schema: "BatchRequest"},
			ok:     respDoc{status: 201, desc: "The records were appended.", schema: "BatchResponse"},
			errors: []int{400, 404, 409, 413, 422},
		}},
		{method: "GET", path: "/records", scoped: true, handler: s.handleReadRange, doc: opDoc{
			id: "readRecords", tag: "records", summary: "Read a range of records",
			desc:   "Returns records in offset order and the offset to continue from. Pass next_offset as from in the following request. With wait, an empty answer is held until records arrive (long polling).",
			params: []paramDoc{paramFrom, paramSince, paramGroup, paramMember, paramEpoch, paramLimit, paramWait},
			ok:     respDoc{status: 200, desc: "The records, possibly none.", schema: "RangeResponse"},
			errors: []int{400, 404, 409},
		}},
		{method: "GET", path: streamPath, scoped: true, handler: s.handleStream, doc: opDoc{
			id: "streamRecords", tag: "records", summary: "Follow the topic as server-sent events",
			desc: `Sends every record as an event named "record", whose id is the offset and whose data is the record as JSON. It starts at the end of the topic unless from, since or group say otherwise. A client that reconnects with Last-Event-ID continues after that offset. Comment lines are sent while there is nothing new.`,
			params: []paramDoc{paramFrom, paramSince, paramGroup, paramMember, paramEpoch,
				{"Last-Event-ID", "header", "integer", "Offset of the last event received. The stream continues after it."}},
			ok:     respDoc{status: 200, desc: "The stream of events.", contentType: "text/event-stream"},
			errors: []int{400, 404, 409},
		}},
		{method: "GET", path: "/records/{offset}", scoped: true, handler: s.handleConsume, doc: opDoc{
			id: "readRecord", tag: "records", summary: "Read one record",
			ok:     respDoc{status: 200, desc: "The record.", schema: "ConsumeResponse"},
			errors: []int{400, 404},
		}},
		{method: "DELETE", path: "/records", scoped: true, handler: s.handleTruncate, doc: opDoc{
			id: "deleteRecordsBefore", tag: "records", summary: "Delete the oldest records",
			desc:   "Removes every record with an offset lower than before. Offsets are not reused.",
			params: []paramDoc{{"before", "query", "integer", "Lowest offset to keep. Required."}},
			ok:     respDoc{status: 200, desc: "The topic after the removal.", schema: "Topic"},
			errors: []int{400, 404},
		}},
		{method: "GET", path: "/export", scoped: true, handler: s.handleExport, doc: opDoc{
			id: "exportRecords", tag: "backup", summary: "Download the records as JSON Lines",
			desc:   "One record per line, in the format of the Record schema. The export covers the records that existed when it started.",
			params: []paramDoc{paramFrom, paramSince},
			ok:     respDoc{status: 200, desc: "The records, one JSON document per line.", contentType: "application/x-ndjson"},
			errors: []int{400, 404},
		}},
		{method: "POST", path: "/import", scoped: true, handler: s.handleImport, doc: opDoc{
			id: "importRecords", tag: "backup", summary: "Append records from JSON Lines",
			desc:   "Appends one record per line, as produced by the export. Timestamps are kept; offsets are assigned again. The import stops at the first invalid line: the records before it stay imported and the answer says how many they are.",
			body:   &bodyDoc{contentType: "application/x-ndjson", desc: "One record per line."},
			ok:     respDoc{status: 200, desc: "What was imported.", schema: "ImportResponse"},
			errors: []int{400, 404, 413},
		}},
		{method: "GET", path: "/consumers", scoped: true, handler: s.handleListConsumers, doc: opDoc{
			id: "listConsumers", tag: "consumers", summary: "List the consumer groups of the topic",
			ok:     respDoc{status: 200, desc: "The groups, with their offset and how far behind they are.", schema: "ConsumerList"},
			errors: []int{404},
		}},
		{method: "GET", path: "/consumers/{group}/offset", scoped: true, handler: s.handleGetOffset, doc: opDoc{
			id: "getConsumerOffset", tag: "consumers", summary: "Read the offset a consumer group committed",
			ok:     respDoc{status: 200, desc: "The position of the group.", schema: "Consumer"},
			errors: []int{404},
		}},
		{method: "PUT", path: "/consumers/{group}/offset", scoped: true, handler: s.handleCommitOffset, doc: opDoc{
			id: "commitConsumerOffset", tag: "consumers", summary: "Commit the offset of a consumer group",
			desc:   "Stores the next offset the group will read, so that it can continue from there later. Commit after processing the records, not before: a consumer that stops half-way then reads them again instead of losing them.",
			body:   &bodyDoc{schema: "CommitRequest"},
			ok:     respDoc{status: 200, desc: "The position of the group.", schema: "Consumer"},
			errors: []int{400, 404, 409},
		}},
		{method: "POST", path: "/consumers/{group}/lease", scoped: true, handler: s.handleAcquireLease, doc: opDoc{
			id: "acquireLease", tag: "consumers", summary: "Hold a consumer group exclusively",
			desc: "Gives the member the group for the ttl, which defaults to 30 seconds and must be from 1s to 2m. " +
				"The same member can call it again to renew, and keeps the epoch. Another member is refused with 409 until the lease expires. " +
				"While a lease is live, a read that uses the group and a commit of its offset must send this member and epoch.",
			body:   &bodyDoc{schema: "LeaseRequest"},
			ok:     respDoc{status: 200, desc: "The member holds the group. A renewal keeps the epoch.", schema: "Lease"},
			errors: []int{400, 404, 409},
		}},
		{method: "DELETE", path: "/consumers/{group}/lease", scoped: true, handler: s.handleReleaseLease, doc: opDoc{
			id: "releaseLease", tag: "consumers", summary: "Give up a consumer group",
			desc:   "Ends the lease when the member and the epoch match. The next holder gets a newer epoch.",
			params: []paramDoc{paramMember, {"epoch", "query", "integer", "Epoch of the lease to release."}},
			ok:     respDoc{status: 204, desc: "The lease was released, or it had already expired."},
			errors: []int{400, 404, 409},
		}},
		{method: "POST", path: "/consumers/{group}/nack", scoped: true, handler: s.handleNack, doc: opDoc{
			id: "nack", tag: "consumers", summary: "Reject the next record of a group",
			desc:   "Copies the record the group would read next into <topic>.dlq and advances the group past it.",
			body:   &bodyDoc{schema: "NackRequest"},
			ok:     respDoc{status: 200, desc: "The record was copied.", schema: "NackResponse"},
			errors: []int{400, 404, 409},
		}},
		{method: "GET", path: "/records/latest", scoped: true, handler: s.handleLatest, doc: opDoc{
			id: "latest", tag: "records", summary: "Read the newest record of a key",
			params: []paramDoc{{"key", "query", "string", "The key to look up."}},
			ok:     respDoc{status: 200, desc: "The record.", schema: "ConsumeResponse"},
			errors: []int{400, 404},
		}},
		{method: "POST", path: "/compact", scoped: true, handler: s.handleCompact, doc: opDoc{
			id: "compact", tag: "topics", summary: "Keep only the newest record of each key",
			ok:     respDoc{status: 200, desc: "How many records were reduced.", schema: "CompactResponse"},
			errors: []int{404, 409},
		}},
		{method: "GET", path: "/snapshot", scoped: true, handler: s.handleSnapshot, doc: opDoc{
			id: "snapshot", tag: "topics", summary: "Download a consistent copy of a topic",
			ok:     respDoc{status: 200, desc: "A tar archive of the topic directory.", contentType: "application/x-tar"},
			errors: []int{404},
		}},
		{method: "POST", path: "/restore", scoped: true, handler: s.handleRestore, doc: opDoc{
			id: "restore", tag: "topics", summary: "Replace a topic with a snapshot",
			body:   &bodyDoc{contentType: "application/x-tar", desc: "A tar archive produced by the snapshot operation."},
			ok:     respDoc{status: 204, desc: "The topic was replaced."},
			errors: []int{400, 404, 409},
		}},
		{method: "GET", path: "/subscriptions", scoped: true, handler: s.handleSubscriptions, doc: opDoc{
			id: "listSubscriptions", tag: "topics", summary: "List webhook subscriptions",
			ok: respDoc{status: 200, desc: "The subscriptions.", schema: "SubscriptionList"},
		}},
		{method: "POST", path: "/subscriptions", scoped: true, handler: s.handleSubscribe, doc: opDoc{
			id: "subscribe", tag: "topics", summary: "Deliver new records to a URL",
			body:   &bodyDoc{schema: "SubscribeRequest"},
			ok:     respDoc{status: 201, desc: "The subscription.", schema: "Subscription"},
			errors: []int{400, 404, 409},
		}},
		{method: "DELETE", path: "/subscriptions/{id}", scoped: true, handler: s.handleUnsubscribe, doc: opDoc{
			id: "unsubscribe", tag: "topics", summary: "Remove a webhook subscription",
			ok:     respDoc{status: 204, desc: "The subscription was removed."},
			errors: []int{404},
		}},
		{method: "POST", path: "/cluster/promote", handler: s.handlePromote, doc: opDoc{
			id: "promote", tag: "operations", summary: "Stop replicating and accept writes",
			ok:     respDoc{status: 200, desc: "The server now accepts writes.", schema: "Status"},
			errors: []int{409},
		}},
		{method: "DELETE", path: "/consumers/{group}/offset", scoped: true, handler: s.handleDeleteOffset, doc: opDoc{
			id: "deleteConsumerOffset", tag: "consumers", summary: "Forget a consumer group",
			ok:     respDoc{status: 204, desc: "The group was removed."},
			errors: []int{404},
		}},

		{method: "GET", path: "/log", handler: s.handleTopicInfo, doc: opDoc{
			id: "getLog", tag: "topics", summary: "Describe the default topic",
			ok: respDoc{status: 200, desc: "The default topic.", schema: "Topic"},
		}},
		{method: "GET", path: "/topics", handler: s.handleListTopics, doc: opDoc{
			id: "listTopics", tag: "topics", summary: "List the topics",
			ok: respDoc{status: 200, desc: "The topics, by name.", schema: "TopicList"},
		}},
		{method: "POST", path: "/topics", handler: s.handleCreateTopic, doc: opDoc{
			id: "createTopic", tag: "topics", summary: "Create a topic",
			desc:   "A topic name has 1 to 100 characters: lowercase letters, digits, '.', '_' and '-', and it starts and ends with a letter or a digit.",
			body:   &bodyDoc{schema: "CreateTopicRequest"},
			ok:     respDoc{status: 201, desc: "The new topic.", schema: "Topic"},
			errors: []int{400, 409},
		}},
		{method: "GET", path: topicPrefix, handler: s.handleTopicInfo, doc: opDoc{
			id: "getTopic", tag: "topics", summary: "Describe a topic",
			ok:     respDoc{status: 200, desc: "The topic.", schema: "Topic"},
			errors: []int{404},
		}},
		{method: "DELETE", path: topicPrefix, handler: s.handleDeleteTopic, doc: opDoc{
			id: "deleteTopic", tag: "topics", summary: "Delete a topic and its records",
			desc:   "The default topic cannot be deleted.",
			ok:     respDoc{status: 204, desc: "The topic was deleted."},
			errors: []int{404, 409},
		}},

		{method: "GET", path: healthPath, handler: s.handleHealth, doc: opDoc{
			id: "health", tag: "operations", summary: "Report that the process is alive", open: true,
			ok: respDoc{status: 200, desc: "The process is running.", schema: "Status"},
		}},
		{method: "GET", path: readyPath, handler: s.handleReady, doc: opDoc{
			id: "ready", tag: "operations", summary: "Report whether the service accepts requests", open: true,
			ok:     respDoc{status: 200, desc: "The service accepts requests.", schema: "Status"},
			errors: []int{503},
		}},
		{method: "GET", path: metricsPath, handler: s.registry.Handler().ServeHTTP, doc: opDoc{
			id: "metrics", tag: "operations", summary: "Metrics in the Prometheus text format",
			ok: respDoc{status: 200, desc: "The metrics.", contentType: "text/plain"},
		}},
		{method: "GET", path: specPath, handler: s.handleSpec, doc: opDoc{
			id: "openapi", tag: "operations", summary: "This document",
			ok: respDoc{status: 200, desc: "The OpenAPI description of the API.", contentType: "application/json"},
		}},
		{method: "GET", path: "/{$}", handler: s.handleServiceInfo, doc: opDoc{
			id: "serviceInfo", tag: "operations", summary: "Name and version of the service",
			ok: respDoc{status: 200, desc: "The service.", schema: "ServiceInfo"},
		}},
	}
}
