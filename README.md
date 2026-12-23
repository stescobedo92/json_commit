# json_commit

A commit log service written in Go. Producers append records to a topic over HTTP and every record gets an offset; consumers read the records back in order, from any offset, as often as they need.

It is one static binary with no dependencies outside the Go standard library. The same binary is the server and the command-line client.

## ✨ Features

- **Topics**: any number of independent logs in one server. The plain `/records` endpoints work on a topic called `default`.
- **Reads that fit the consumer**: one record, a range, a request that waits until records arrive (long polling), or a live stream (server-sent events).
- **Batches**: several records appended together, all or none.
- **Conditional appends**: a write is stored only when the next offset, or the latest record of a key, is still the one the client read.
- **Consumer groups**: a group commits the offset it has processed and continues from there later. A lease keeps a single member reading the group.
- **Idempotent writes**: with an `Idempotency-Key`, a request that is retried stores its records once. The key is kept on disk until it expires.
- **Storage on disk**: append-only segment files with checksums and an index. After a crash the log is recovered when the server starts. Without a data directory everything stays in memory.
- **Retention**: keep the newest records by count, by size or by age, for the whole server or for one topic.
- **Compaction**: keep the newest record of each key. Older copies stay at their offsets as tombstones and disappear from range reads.
- **Dead letter**: a group can reject its next record. The copy goes to `<topic>.dlq` and the group moves on.
- **Filters**: a read or a tail can ask for one key, a key prefix, or one header.
- **Partitions**: a topic can hold several logs. A key always lands on the same one.
- **Webhooks**: a subscription receives new records at a URL.
- **Backup**: export a topic as JSON Lines, or download a tar that keeps offsets, groups and idempotency keys.
- **A replica**: one process can copy another and stay read-only until it is promoted.
- **Access control**: API keys that may read and write, keys that may only read, and a rate limit per client.
- **Operations**: health and readiness checks, Prometheus metrics, structured logs and an orderly shutdown.
- **A described API**: the server publishes its own OpenAPI document at `/openapi.json`.

## 🚀 Getting started

Go 1.24 or later is needed to build it.

```bash
git clone https://github.com/stescobedo92/json_commit.git
cd json_commit
go build -o json_commit .

./json_commit --data-dir ./data      # listens on :8080
```

In another terminal:

```bash
./json_commit produce "hello world"  # prints the offset: 0
./json_commit read                   # prints: hello world
./json_commit tail                   # prints new records as they arrive
```

Or with Docker:

```bash
docker build -t json_commit .
docker run -p 8080:8080 -v json_commit_data:/data json_commit
```

The image stores the topics in `/data` and runs as an unprivileged user.

## 📖 API

Every operation on records exists in two forms. The short one, such as `/records`, works on the topic `default`. The long one, `/topics/{topic}/records`, works on the topic in the path. The table shows the short form.

| Method and path | What it does |
| --- | --- |
| `POST /records` | Append a record |
| `POST /records/batch` | Append several records, all or none |
| `GET /records/{offset}` | Read one record |
| `GET /records` | Read a range of records |
| `GET /records/latest?key=` | Read the newest record of a key |
| `GET /records/stream` | Follow the topic as server-sent events |
| `DELETE /records?before=N` | Delete the records below offset N |
| `GET /consumers` | List the consumer groups |
| `GET`, `PUT`, `DELETE /consumers/{group}/offset` | Read, commit or forget the offset of a group |
| `POST`, `DELETE /consumers/{group}/lease` | Hold a group exclusively, or give it up |
| `POST /consumers/{group}/nack` | Copy the group's next record to `<topic>.dlq` and move on |
| `POST /compact` | Keep only the newest record of each key |
| `GET /snapshot`, `POST /restore` | Download and replace a topic as a tar, offsets included |
| `GET`, `POST /subscriptions`, `DELETE /subscriptions/{id}` | List, add and remove a webhook |
| `GET /export`, `POST /import` | Back up and restore as JSON Lines. Import assigns new offsets |
| `GET /log` | Describe the topic `default` |
| `GET /topics`, `POST /topics` | List and create topics |
| `GET`, `DELETE /topics/{topic}` | Describe and delete a topic |
| `POST /cluster/promote` | Stop copying a primary and accept writes |
| `GET /healthz`, `GET /readyz` | Liveness and readiness |
| `GET /metrics` | Prometheus metrics |
| `GET /openapi.json` | The full description of the API |

Errors are JSON objects such as `{"error": "offset not found"}`, with the matching status code.

### Append a record

The value is Base64, because a record can hold any bytes. `key` and `headers` are optional.

```bash
curl -X POST http://localhost:8080/records \
  -d '{"record": {"value": "SGVsbG8gV29ybGQh", "key": "user-1", "headers": {"kind": "greeting"}}}'
```

```json
{"offset": 0}
```

The server assigns the offset and the timestamp. A payload it cannot read gets `400 Bad Request`:

```json
{"error": "Invalid request payload"}
```

Writing to a topic that does not exist creates it:

```bash
curl -X POST http://localhost:8080/topics/orders/records -d '{"record": {"value": "b3JkZXIgNDI="}}'
```

### Append a batch

```bash
curl -X POST http://localhost:8080/records/batch \
  -d '{"records": [{"value": "YQ=="}, {"value": "Yg=="}, {"value": "Yw=="}]}'
```

```json
{"first_offset": 1, "last_offset": 3, "count": 3}
```

The records get consecutive offsets. If the server dies while it writes the batch, none of it is kept.

### Append only when the log is unchanged

`expected_offset` is the offset the new record must get. `expected_key_offset` is the offset of the latest record with the same key, and `null` means that key must not have a record yet. The server checks the condition as it appends, so two clients that read the same state cannot both write.

```bash
curl -X POST http://localhost:8080/records \
  -d '{"record": {"key": "acct-1", "value": "djE="}, "expected_offset": 0, "expected_key_offset": null}'
```

A condition that no longer holds gets `409 Conflict`:

```json
{"error": "the log changed since it was read"}
```

The same fields work on a batch. Every record in that batch has to carry the same key. From the command line:

```bash
json_commit produce --key acct-1 --expected-offset 0 --expect-new-key "v1"
json_commit produce --key acct-1 --expected-key-offset 0 "v2"
```

### Read

```bash
curl http://localhost:8080/records/0
```

```json
{"record": {"offset": 0, "timestamp": "2026-01-02T15:04:05.123Z", "key": "user-1", "headers": {"kind": "greeting"}, "value": "SGVsbG8gV29ybGQh"}}
```

A range returns the records and the offset to continue from:

```bash
curl "http://localhost:8080/records?from=0&limit=100"
```

```json
{"records": [{"offset": 0, "...": "..."}], "next_offset": 1}
```

| Parameter | Meaning |
| --- | --- |
| `from` | An offset, `earliest` or `latest`. The default is `earliest`. |
| `since` | Start at the first record with this timestamp or a later one, such as `2026-01-02T15:04:05Z`. The lookup uses the timestamp index. |
| `group` | Start at the offset this consumer group committed. |
| `key` | Return only records with this key. |
| `key_prefix` | Return only records whose key starts with this text. |
| `header` | Return only records with this header, written as `name=value`. |
| `partition` | Read one partition. The default is `0`. |
| `limit` | Maximum number of records, from 1 to 1000. The default is 100. |
| `wait` | With nothing to return, wait up to this long for new records: `30s`, or a number of seconds. At most 60 seconds. |

A consumer loops: read from `next_offset`, process, repeat. With `wait` the loop does not spin while the topic is quiet:

```bash
curl "http://localhost:8080/records?from=4&wait=30s"
```

A `from` below the oldest record starts at the oldest one. A `from` past the end is pulled back to the end.

The newest record of a key, after compaction or not:

```bash
curl "http://localhost:8080/records/latest?key=acct-1"
```

### Follow a topic live

```bash
curl -N "http://localhost:8080/records/stream?from=earliest"
```

```
id: 0
event: record
data: {"offset":0,"timestamp":"2026-01-02T15:04:05.123Z","value":"SGVsbG8gV29ybGQh"}
```

The stream starts at the end of the topic unless `from`, `since` or `group` say otherwise. The `id` of an event is its offset, so a client that reconnects with the `Last-Event-ID` header, as browsers do, continues where it stopped. `key`, `key_prefix` and `header` filter the events the same way they filter a range.

A browser's `EventSource` cannot set `Authorization`. Put the API key in the query string of the stream only:

```bash
curl -N "http://localhost:8080/records/stream?access_token=write-secret"
```

### Consumer groups

A group stores the next offset it will read. Commit after processing the records, not before: a consumer that stops half-way then reads them again instead of losing them.

```bash
curl "http://localhost:8080/records?group=billing&wait=30s"     # read from where the group left off
curl -X PUT http://localhost:8080/consumers/billing/offset -d '{"offset": 4}'
curl http://localhost:8080/consumers/billing/offset
```

```json
{"group": "billing", "offset": 4, "lag": 0}
```

`lag` is the number of records the group has not read yet.

### One reader at a time

A group on its own is a bookmark: two processes that use it read the same records. A lease makes one of them the reader. The other waits until the lease expires or is released, then takes over, and the first can no longer commit.

```bash
curl -X POST http://localhost:8080/consumers/billing/lease -d '{"member": "billing-1", "ttl": "30s"}'
```

```json
{"group": "billing", "member": "billing-1", "epoch": 1, "offset": 0, "lag": 4, "expires": "2026-01-02T15:04:35Z"}
```

Renew it with the same request before it expires. The epoch stays. After it expires, the next holder gets the next epoch, and a commit that still carries the old one is refused. While the lease is live, a read that uses the group and a commit of its offset send the member and the epoch:

```bash
curl "http://localhost:8080/records?group=billing&member=billing-1&epoch=1&wait=30s"
curl -X PUT http://localhost:8080/consumers/billing/offset \
  -d '{"offset": 4, "member": "billing-1", "epoch": 1}'
curl -X DELETE "http://localhost:8080/consumers/billing/lease?member=billing-1&epoch=1"
```

`json_commit tail` does the acquire, the renewal and the release:

```bash
json_commit tail --group billing --member billing-1
```

Use a different member name for each process. A read that does not name the group is unchanged: the lease guards the group, not the topic.

### Reject one record

`nack` copies the record the group would read next into `<topic>.dlq` and advances the group by one. The copy keeps the key and the value, and adds `json_commit.dlq.topic`, `json_commit.dlq.offset`, `json_commit.dlq.group` and, when you send one, `json_commit.dlq.reason`. A topic whose name already ends in `.dlq` cannot be nacked again. While a lease is live, send the same member and epoch as for a commit.

```bash
curl -X POST http://localhost:8080/consumers/billing/nack \
  -d '{"reason": "bad payload", "member": "billing-1", "epoch": 1}'
```

```json
{"dlq_offset": 0}
```

When the group has already read every record, the answer is `409` and nothing is copied.

### Retry without duplicates

A client that gets no answer cannot know whether its record was stored. With an `Idempotency-Key` it can send the request again:

```bash
curl -X POST http://localhost:8080/records \
  -H "Idempotency-Key: invoice-7" -d '{"record": {"value": "cGF5"}}'
```

The first request answers `201 Created`. A repeat with the same key and the same body stores nothing and answers `200 OK` with the same offset and the header `Idempotent-Replayed: true`. The same key with a different body is refused with `422`.

Keys are kept for 10 minutes, up to 10,000 per topic. With a data directory they are stored next to the topic, so a retry after a restart still gets the first offset. A crash in the moment after the record is stored and before the key is saved can still lose the key.

### Back up and restore

```bash
curl http://localhost:8080/topics/orders/export > orders.jsonl
curl -X POST http://localhost:8080/topics/orders-copy/import --data-binary @orders.jsonl
```

```json
{"imported": 3, "first_offset": 0, "last_offset": 2}
```

The export has one record per line. The import keeps the timestamps and assigns new offsets. It stops at the first line it cannot read; the answer says which line it was and how many records were imported before it.

A snapshot is a tar of the topic directory, taken while no append runs. Offsets, consumer groups and idempotency keys come back as they were. The topic has to be on disk.

```bash
curl http://localhost:8080/topics/orders/snapshot > orders.tar
curl -X POST http://localhost:8080/topics/orders/restore --data-binary @orders.tar
```

`POST /restore` replaces the topic and answers `204`. `json_commit snapshot --topic orders` writes the same tar to standard output.

### Keep the newest value of a key

`POST /compact` rewrites each segment. For every key, the newest record stays. Each older copy stays at its offset, with an empty value and the header `json_commit.superseded: 1`. A range read skips those copies. `GET /records/{offset}` still returns the tombstone. Records with no key are left alone.

```bash
curl -X POST http://localhost:8080/topics/orders/compact
```

```json
{"compacted": 12}
```

Creating a topic with `"compact": true` repeats that on the retention interval.

### Partitions and retention of one topic

`partitions` is how many logs the topic holds, from 1 to 64. A record with a key always goes to the same partition. Records with no key take turns. `partition` on a read selects one of them. The default is partition 0, which is the whole topic when there is only one.

`retention` overrides the server limits for that topic. `max_age` is a duration such as `24h`. A zero field sets no limit.

```bash
curl -X POST http://localhost:8080/topics \
  -d '{"name": "orders", "partitions": 4, "compact": true, "retention": {"max_records": 100000, "max_age": "168h"}}'
```

### Webhooks

A subscription posts each new batch to a URL as `{"topic": "orders", "records": [...]}`. The offset moves forward only after a `2xx`. A failed delivery is tried again later, and `failures` counts the streak.

```bash
curl -X POST http://localhost:8080/topics/orders/subscriptions \
  -d '{"url": "https://example.com/hooks/orders"}'
curl http://localhost:8080/topics/orders/subscriptions
curl -X DELETE http://localhost:8080/topics/orders/subscriptions/SUBSCRIPTION_ID
```

The subscription starts at the end of the topic, so it does not replay records that were already there.

### A replica

`--replica-of` is the URL of the server to copy. The copy refuses writes with `409` until it is promoted. Promotion stops the copy and accepts writes. There is no election: you choose when the copy becomes the writer.

```bash
json_commit --data-dir ./replica --replica-of http://primary:8080
curl -X POST http://localhost:8080/cluster/promote
```

The offsets match while the copy has every record the primary still has. If the primary has already deleted records the copy never saw, the copy stops at that gap and logs it.

With API keys set, each successful append also writes one JSON record to the topic `_audit`: the topic, the offset, how many records, the request id, and a short fingerprint of the key. The key itself is not stored. The audit topic is not audited again.

## 🧑‍💻 Command line

```bash
json_commit produce "first" "second"            # one record per argument
cat events.txt | json_commit produce            # one record per line
json_commit produce --topic orders --key order-42 --header kind=created "paid"

json_commit read --from 10 --limit 5            # values only
json_commit read --key acct-1 --json             # only that key
json_commit read --json 3                       # the whole record at offset 3
json_commit tail --group billing                # follow, and remember the position
json_commit tail --group billing --member billing-1   # one reader at a time
json_commit nack --group billing --reason "bad payload"
json_commit consumers
json_commit consumers commit --group billing --offset 4
json_commit consumers reset --group billing

json_commit info --topic orders
json_commit topics create orders
json_commit snapshot --topic orders > orders.tar
json_commit export --topic orders > orders.jsonl
json_commit import --topic orders-copy < orders.jsonl
json_commit health
```

Flags go before the other arguments. The client reads the server address from `--server` or `JSON_COMMIT_SERVER` (default `http://localhost:8080`), and the key from `--api-key` or `JSON_COMMIT_API_KEY`. `json_commit <command> -h` lists the flags of a command.

## 📦 Go client

```go
import "github.com/stescobedo92/json_commit/client"

c, err := client.New("http://localhost:8080", client.WithTopic("orders"))
if err != nil {
	log.Fatal(err)
}

offset, err := c.Produce(ctx, client.Record{Key: "order-42", Value: []byte("created")})

// Process every record, continuing where the group left off the last time.
err = c.Tail(ctx, client.TailOptions{Group: "billing"}, func(r client.Record) error {
	fmt.Printf("%d: %s\n", r.Offset, r.Value)
	return nil // the offset is committed once the record is processed
})
```

## ⚙️ Configuration

Every flag of the server can also be set with an environment variable named after it: `--data-dir` is `JSON_COMMIT_DATA_DIR`. A flag wins over its variable.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--addr` | `:8080` | Address to listen on |
| `--data-dir` | none | Directory to store the topics in. Without it they live in memory and are lost on exit |
| `--fsync` | `always` | When appends are forced to disk: `always` (before answering), an interval such as `1s`, or `never` |
| `--segment-bytes` | `64MiB` | Size at which a topic starts a new file |
| `--retention-records` | `0` | Keep at most this many records per topic |
| `--retention-bytes` | `0` | Keep at most this much per topic, such as `1GiB` |
| `--retention-age` | `0` | Delete records older than this, such as `168h` |
| `--max-record-bytes` | `1MiB` | Largest record: key, headers and value together. At most `256MiB` |
| `--max-body-bytes` | `16MiB` | Largest JSON request |
| `--auto-create-topics` | `true` | Create a topic the first time something is written to it |
| `--idempotency-ttl` | `10m` | How long an `Idempotency-Key` is remembered. `0` turns the feature off |
| `--api-keys` | none | Comma-separated keys that may read and write |
| `--read-api-keys` | none | Comma-separated keys that may only read |
| `--rate-limit` | `0` | Requests per second allowed to each client address |
| `--rate-burst` | `0` | Requests a client may make at once. `0` means one second's worth |
| `--trusted-proxies` | none | Comma-separated addresses or CIDRs whose `X-Forwarded-For` is trusted |
| `--cors-origin` | none | Value of `Access-Control-Allow-Origin`. `*` allows any origin |
| `--max-appends` | `0` | How many appends may run at once. Further ones answer `429`. `0` sets no limit |
| `--replica-of` | none | Copy records from this server URL and refuse writes until `POST /cluster/promote` |
| `--tls-cert`, `--tls-key` | none | Certificate and private key. Set both to serve HTTPS |
| `--index-stride` | `1` | Records per in-memory index entry of a sealed segment |
| `--compress` | `false` | Gzip a segment once it will receive no more records |
| `--shutdown-timeout` | `15s` | How long to wait for requests in progress when stopping |
| `--log-level` | `info` | `debug`, `info`, `warn` or `error` |
| `--log-format` | `text` | `text` or `json` |

A limit of `0` means no limit. Sizes accept `KB`, `MB`, `GB` (powers of 1000) and `KiB`, `MiB`, `GiB` (powers of 1024).

## 💾 Storage and durability

With `--data-dir`, each topic is a directory of segment files:

```
data/topics/topic-orders/
  00000000000000000000.log     records of partition 0, or 000....log.gz once the segment is sealed and --compress is on
  00000000000000000000.index   where each record starts
  00000000000000041232.log     the segment being written
  consumers.json               offsets and leases of the consumer groups
  idempotency.json             keys that have not expired
  config.json                  partitions, compaction and the topic's own retention
  subscriptions.json           webhook URLs and how far each one has delivered
  p1/                          partition 1, when the topic has more than one. Partition 0 stays in this directory
```

- **Appends** go to the end of the newest segment. With `--fsync always`, the default, the server answers only after the record is on disk. An interval or `never` is faster, and can lose the last appends if the machine loses power; a crash of the server alone loses nothing. If that happens, the offsets of the lost records are given to the records that come next, and a consumer group that had read past them continues from the new end.
- **Recovery**: when the server starts it checks the newest segment of every topic from start to end and removes a record or a batch that was cut off half-way. Older segments are complete by construction, and their index is rebuilt if it is missing.
- **Checksums**: every record is stored with a checksum, which is verified on every read. A damaged record is reported as an error instead of being returned.
- **Retention** is applied on every append, and every 30 seconds for the age limit. Records past a limit stop being readable at once. Their disk space is freed when the whole segment is past the limit, so a topic can use up to one segment more than its limit.
- **Offsets are never reused**, not even after the records are deleted.
- **Timestamps** are assigned by the server and never go backwards, even if the clock of the machine does.
- **One server per directory**: the server locks its data directory, and a second one pointed at the same directory refuses to start.

With `--index-stride 1`, the position of every record is kept in memory: 16 bytes per record. A larger stride keeps one entry every N records of a sealed segment and scans from that entry to the record you asked for. The segment still being written keeps an entry per record.

## 🔒 Security

Without keys the API is open to anyone who can reach it, and the server says so when it starts. With `--api-keys` or `--read-api-keys`, every request needs a key, except the health checks:

```bash
JSON_COMMIT_API_KEYS=write-secret JSON_COMMIT_READ_API_KEYS=read-secret json_commit --data-dir ./data

curl -H "Authorization: Bearer write-secret" -X POST http://localhost:8080/records -d '{"record": {"value": "aGk="}}'
curl -H "Authorization: Bearer read-secret" http://localhost:8080/records
```

A read-only key can use the `GET` operations. Prefer the environment variables to the flags: the arguments of a process are visible to other users of the machine.

`--tls-cert` and `--tls-key` make the process serve HTTPS. Without them it speaks plain HTTP, and a proxy can terminate TLS instead.

Behind a proxy, pass the proxy's address or CIDR in `--trusted-proxies`. The rate limit then uses the client in `X-Forwarded-For`. Without that list, every client looks like the proxy.

`--cors-origin` sets `Access-Control-Allow-Origin` and answers `OPTIONS`. `*` allows any origin.

## 📊 Operations

- `GET /healthz` answers `200` while the process runs. `GET /readyz` answers `503` once the server starts to shut down.
- `GET /metrics` reports requests by route and status, request durations, records and bytes appended and read, the size and the offsets of every topic, and the lag of every consumer group.
- Every request is logged with its route, status, duration and a request id. The id is returned in the `X-Request-Id` header, and one sent by the client is kept.
- On `SIGINT` or `SIGTERM` the server stops accepting connections, ends the streams, waits for the requests in progress and closes the topics.

## 🛠 Development

```bash
go test -race ./...
```

The tests cover the log (in memory and on disk, including recovery from damaged files), the HTTP API through a real server, the Go client and the command line.

Pushing a tag such as `v1.2.0` builds the binaries for Linux, macOS and Windows and publishes them as a GitHub release. `bash scripts/build-release.sh v1.2.0` builds the same archives locally.

## Limits

- A replica copies one primary. It does not elect a leader, and the offsets match only while the replica has not missed records the primary already deleted.
- A crash in the moment between storing a record and storing its idempotency key can forget that key. A restart by itself does not.
- A browser's `EventSource` cannot set `Authorization`. Pass the API key as `access_token` on `/records/stream`.
- Compaction keeps the old offset. The value becomes empty and the record is marked `json_commit.superseded`. The rewritten segment is smaller. A range read skips the tombstone. `GET /records/{offset}` still returns it.
- `since` uses the timestamp stored with every record. With `--index-stride` above 1 that lookup scans from the previous index entry.

## Clients

`clients/python/json_commit.py` and `clients/typescript/src/index.ts` speak the HTTP API described by `/openapi.json`: produce, conditional append, read, filter, latest-by-key, nack, lease and commit.
