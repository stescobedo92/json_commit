package server

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

var pathParamRE = regexp.MustCompile(`\{(\w+)\}`)

var pathParamDocs = map[string]paramDoc{
	"topic":  {"topic", "path", "string", "Name of the topic."},
	"offset": {"offset", "path", "integer", "Offset of the record."},
	"group":  {"group", "path", "string", "Name of the consumer group: 1 to 100 letters, digits, '.', '_' and '-'."},
	"id":     {"id", "path", "string", "Identifier of the subscription."},
}

// buildSpec writes the OpenAPI document for the routes.
func buildSpec(routes []route, version string) []byte {
	paths := map[string]map[string]any{}
	add := func(path, id string, rt route) {
		path = strings.Replace(path, "{$}", "", 1) // the router's way of saying "exactly this path"
		if paths[path] == nil {
			paths[path] = map[string]any{}
		}
		paths[path][strings.ToLower(rt.method)] = operation(path, id, rt.doc)
	}
	for _, rt := range routes {
		add(rt.path, rt.doc.id, rt)
		if rt.scoped {
			add(topicPrefix+rt.path, rt.doc.id+"InTopic", rt)
		}
	}

	doc := map[string]any{
		"openapi": "3.0.3",
		"info": map[string]any{
			"title":   "json_commit",
			"version": version,
			"description": "A commit log service: append records to topics and read them back by offset.\n\n" +
				"Every operation on records exists in two forms. The short one, such as /records, works on the topic named \"default\". " +
				"The long one, such as /topics/{topic}/records, works on the topic in the path.\n\n" +
				"Errors are JSON objects with an \"error\" message.",
		},
		"tags": []any{
			map[string]any{"name": "records", "description": "Append and read records."},
			map[string]any{"name": "consumers", "description": "Offsets committed by consumer groups."},
			map[string]any{"name": "topics", "description": "Create, describe and delete topics."},
			map[string]any{"name": "backup", "description": "Export and import records."},
			map[string]any{"name": "operations", "description": "Health, metrics and this document."},
		},
		"paths": paths,
		"components": map[string]any{
			"schemas": schemas(),
			"securitySchemes": map[string]any{
				"apiKey": map[string]any{
					"type":   "http",
					"scheme": "bearer",
					"description": "Needed only when the server was started with API keys. " +
						"A read-only key may use the GET operations. The header X-API-Key is accepted too.",
				},
			},
		},
		"security": []any{map[string]any{"apiKey": []any{}}},
	}
	out, err := json.Marshal(doc)
	if err != nil {
		panic("server: building the OpenAPI document: " + err.Error())
	}
	return out
}

func operation(path, id string, d opDoc) map[string]any {
	op := map[string]any{
		"operationId": id,
		"summary":     d.summary,
		"tags":        []string{d.tag},
	}
	if d.desc != "" {
		op["description"] = d.desc
	}
	if d.open {
		op["security"] = []any{}
	}

	var params []any
	for _, m := range pathParamRE.FindAllStringSubmatch(path, -1) {
		params = append(params, parameter(pathParamDocs[m[1]]))
	}
	for _, p := range d.params {
		params = append(params, parameter(p))
	}
	if len(params) > 0 {
		op["parameters"] = params
	}

	if d.body != nil {
		body := map[string]any{"required": true, "content": content(d.body.schema, d.body.contentType)}
		if d.body.desc != "" {
			body["description"] = d.body.desc
		}
		op["requestBody"] = body
	}

	ok := map[string]any{"description": d.ok.desc}
	if d.ok.schema != "" || d.ok.contentType != "" {
		ok["content"] = content(d.ok.schema, d.ok.contentType)
	}
	responses := map[string]any{strconv.Itoa(d.ok.status): ok}
	for _, code := range d.errors {
		responses[strconv.Itoa(code)] = map[string]any{
			"description": http.StatusText(code),
			"content":     content("Error", ""),
		}
	}
	op["responses"] = responses
	return op
}

func parameter(p paramDoc) map[string]any {
	out := map[string]any{
		"name":        p.name,
		"in":          p.in,
		"description": p.desc,
		"schema":      map[string]any{"type": p.typ},
	}
	if p.in == "path" {
		out["required"] = true
	}
	return out
}

// content describes a body: a JSON document with the given schema, or text
// of another content type.
func content(schema, contentType string) map[string]any {
	if schema != "" {
		return map[string]any{"application/json": map[string]any{"schema": ref(schema)}}
	}
	return map[string]any{contentType: map[string]any{"schema": map[string]any{"type": "string"}}}
}

func ref(schema string) map[string]any {
	return map[string]any{"$ref": "#/components/schemas/" + schema}
}

func object(required []string, properties map[string]any) map[string]any {
	out := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

func prop(typ, format, desc string) map[string]any {
	out := map[string]any{"type": typ}
	if format != "" {
		out["format"] = format
	}
	if desc != "" {
		out["description"] = desc
	}
	return out
}

func nullable(p map[string]any) map[string]any {
	p["nullable"] = true
	return p
}

func array(items map[string]any) map[string]any {
	return map[string]any{"type": "array", "items": items}
}

func schemas() map[string]any {
	headers := map[string]any{
		"type":                 "object",
		"additionalProperties": map[string]any{"type": "string"},
		"description":          "Free-form metadata.",
	}
	return map[string]any{
		"RecordInput": object(nil, map[string]any{
			"key":     prop("string", "", "Optional key, for example the id of the entity the record is about."),
			"headers": headers,
			"value":   prop("string", "byte", "The content of the record, in Base64."),
		}),
		"Record": object([]string{"offset", "timestamp", "value"}, map[string]any{
			"offset":    prop("integer", "int64", "Position of the record in the topic."),
			"timestamp": prop("string", "date-time", "When the record was appended. Never earlier than the record before it."),
			"key":       prop("string", "", ""),
			"headers":   headers,
			"value":     prop("string", "byte", "The content of the record, in Base64."),
		}),
		"ProduceRequest": object([]string{"record"}, map[string]any{
			"record":              ref("RecordInput"),
			"expected_offset":     prop("integer", "int64", "Append only when the next offset of the topic is this one."),
			"expected_key_offset": nullable(prop("integer", "int64", "Append only when the latest record of the key has this offset. Null means the key has no record yet.")),
		}),
		"ProduceResponse": object([]string{"offset"}, map[string]any{"offset": prop("integer", "int64", "Offset of the new record.")}),
		"BatchRequest": object([]string{"records"}, map[string]any{
			"records":             array(ref("RecordInput")),
			"expected_offset":     prop("integer", "int64", "Append only when the next offset of the topic is this one."),
			"expected_key_offset": nullable(prop("integer", "int64", "Append only when the latest record of every record's key has this offset. The records must share one key. Null means that key has no record yet.")),
		}),
		"BatchResponse": object([]string{"first_offset", "last_offset", "count"}, map[string]any{
			"first_offset": prop("integer", "int64", ""),
			"last_offset":  prop("integer", "int64", ""),
			"count":        prop("integer", "", ""),
		}),
		"ConsumeResponse": object([]string{"record"}, map[string]any{"record": ref("Record")}),
		"RangeResponse": object([]string{"records", "next_offset"}, map[string]any{
			"records":     array(ref("Record")),
			"next_offset": prop("integer", "int64", "Offset to pass as from in the next request."),
		}),
		"Topic": object([]string{"name", "lowest_offset", "next_offset", "records", "bytes"}, map[string]any{
			"name":            prop("string", "", ""),
			"lowest_offset":   prop("integer", "int64", "Offset of the oldest record that can be read."),
			"highest_offset":  nullable(prop("integer", "int64", "Offset of the newest record. Null while the topic is empty.")),
			"next_offset":     prop("integer", "int64", "Offset the next record will get."),
			"records":         prop("integer", "int64", "Number of records the topic holds."),
			"bytes":           prop("integer", "int64", "Size of those records as stored."),
			"segments":        prop("integer", "", "Number of files the topic is stored in."),
			"first_timestamp": nullable(prop("string", "date-time", "")),
			"last_timestamp":  nullable(prop("string", "date-time", "")),
			"persistent":      prop("boolean", "", "Whether the topic is stored on disk."),
		}),
		"TopicList": object([]string{"topics"}, map[string]any{"topics": array(ref("Topic"))}),
		"CreateTopicRequest": object([]string{"name"}, map[string]any{
			"name":       prop("string", "", ""),
			"partitions": prop("integer", "", "Independent logs inside the topic. The default is 1. A key always goes to the same one."),
			"compact":    prop("boolean", "", "Keep only the newest record of each key."),
			"retention":  ref("Retention"),
		}),
		"Consumer": object([]string{"group", "offset", "lag"}, map[string]any{
			"group":         prop("string", "", ""),
			"offset":        prop("integer", "int64", "The next offset the group will read."),
			"lag":           prop("integer", "int64", "Records the group has not read yet."),
			"member":        prop("string", "", "Member that holds the group's lease, when one is live."),
			"epoch":         prop("integer", "int64", "Epoch of that lease."),
			"lease_expires": prop("string", "date-time", "When the lease ends if it is not renewed."),
		}),
		"ConsumerList": object([]string{"consumers"}, map[string]any{"consumers": array(ref("Consumer"))}),
		"CommitRequest": object([]string{"offset"}, map[string]any{
			"offset": prop("integer", "int64", "The next offset the group will read: one more than the last record it processed."),
			"member": prop("string", "", "Member that holds the lease, when the group has one."),
			"epoch":  prop("integer", "int64", "Epoch of that lease."),
		}),
		"LeaseRequest": object([]string{"member"}, map[string]any{
			"member": prop("string", "", "Name of the process that will hold the group. Use a different name for each process."),
			"ttl":    prop("string", "", "How long the lease lasts without a renewal, such as 30s. From 1s to 2m. The default is 30s."),
		}),
		"Lease": object([]string{"group", "member", "epoch", "offset", "lag", "expires"}, map[string]any{
			"group":   prop("string", "", ""),
			"member":  prop("string", "", ""),
			"epoch":   prop("integer", "int64", "Stays the same when this member renews, and grows when the holder changes."),
			"offset":  prop("integer", "int64", "Where the group will read next."),
			"lag":     prop("integer", "int64", ""),
			"expires": prop("string", "date-time", "When the lease ends if it is not renewed."),
		}),
		"ImportResponse": object([]string{"imported"}, map[string]any{
			"imported":     prop("integer", "", "Number of records appended."),
			"first_offset": prop("integer", "int64", ""),
			"last_offset":  prop("integer", "int64", ""),
			"error":        prop("string", "", "Why the import stopped, when it did."),
		}),
		"Status": object([]string{"status"}, map[string]any{"status": prop("string", "", "")}),
		"ServiceInfo": object([]string{"name", "version"}, map[string]any{
			"name":    prop("string", "", ""),
			"version": prop("string", "", ""),
			"openapi": prop("string", "", "Path of the OpenAPI document."),
		}),
		"Error": object([]string{"error"}, map[string]any{"error": prop("string", "", "What went wrong.")}),
		"NackRequest": object(nil, map[string]any{
			"member": prop("string", "", "Member that holds the lease, when the group has one."),
			"epoch":  prop("integer", "int64", "Epoch of that lease."),
			"reason": prop("string", "", "Why the record was rejected. Stored on the copy."),
		}),
		"NackResponse":    object([]string{"dlq_offset"}, map[string]any{"dlq_offset": prop("integer", "int64", "Offset of the copy in the dead-letter topic.")}),
		"CompactResponse": object([]string{"compacted"}, map[string]any{"compacted": prop("integer", "", "Records reduced to a tombstone.")}),
		"Retention": object(nil, map[string]any{
			"max_records": prop("integer", "", "Keep at most this many records. 0 keeps them all."),
			"max_bytes":   prop("integer", "int64", "Keep at most this many bytes."),
			"max_age":     prop("string", "", "Delete records older than this, such as 24h."),
		}),
		"SubscribeRequest": object([]string{"url"}, map[string]any{"url": prop("string", "", "Where each batch of new records is posted.")}),
		"Subscription": object([]string{"id", "url", "offset"}, map[string]any{
			"id":       prop("string", "", ""),
			"url":      prop("string", "", ""),
			"offset":   prop("integer", "int64", "The next record the subscription will deliver."),
			"failures": prop("integer", "", "Deliveries in a row that failed."),
			"error":    prop("string", "", "The last delivery error."),
		}),
		"SubscriptionList": object([]string{"subscriptions"}, map[string]any{"subscriptions": array(ref("Subscription"))}),
	}
}

func (s *Server) handleSpec(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write(s.spec)
}
