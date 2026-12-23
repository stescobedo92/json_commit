// Client for the json_commit HTTP API.
// The shapes follow the server's OpenAPI document at /openapi.json.

export class APIError extends Error {
  constructor(
    readonly status: number,
    readonly message: string,
  ) {
    super(`${message} (HTTP ${status})`);
  }
}

export interface Record {
  offset: number;
  timestamp: string;
  value: Uint8Array;
  key?: string;
  headers?: { [name: string]: string };
}

export interface Lease {
  group: string;
  member: string;
  epoch: number;
  offset: number;
  lag: number;
  expires: string;
}

export class Client {
  constructor(
    private readonly baseUrl: string,
    private readonly apiKey = "",
    private readonly topic = "",
  ) {
    this.baseUrl = baseUrl.replace(/\/$/, "");
  }

  async produce(
    value: Uint8Array,
    options: {
      key?: string;
      headers?: { [name: string]: string };
      idempotencyKey?: string;
      expectedOffset?: number;
      expectedKeyOffset?: number | null;
    } = {},
  ): Promise<number> {
    const body: { [name: string]: unknown } = {
      record: inputOf(value, options.key, options.headers),
    };
    if (options.expectedOffset !== undefined) body.expected_offset = options.expectedOffset;
    if (options.expectedKeyOffset !== undefined) body.expected_key_offset = options.expectedKeyOffset;
    const headers: { [name: string]: string } = {};
    if (options.idempotencyKey) headers["Idempotency-Key"] = options.idempotencyKey;
    const out = await this.json("POST", this.topicPath("/records"), body, headers);
    return Number(out.offset);
  }

  async latest(key: string): Promise<Record> {
    const out = await this.json("GET", this.topicPath("/records/latest") + "?key=" + encodeURIComponent(key));
    return recordOf(out.record as RawRecord);
  }

  async readRange(options: {
    from?: string;
    key?: string;
    keyPrefix?: string;
    header?: string;
    group?: string;
    limit?: number;
  } = {}): Promise<{ records: Record[]; nextOffset: number }> {
    const query = new URLSearchParams();
    if (options.from) query.set("from", options.from);
    if (options.key) query.set("key", options.key);
    if (options.keyPrefix) query.set("key_prefix", options.keyPrefix);
    if (options.header) query.set("header", options.header);
    if (options.group) query.set("group", options.group);
    if (options.limit) query.set("limit", String(options.limit));
    const qs = query.toString();
    const out = await this.json("GET", this.topicPath("/records") + (qs ? "?" + qs : ""));
    return {
      records: (out.records as RawRecord[]).map(recordOf),
      nextOffset: Number(out.next_offset),
    };
  }

  async nack(group: string, options: { reason?: string; member?: string; epoch?: number } = {}): Promise<number> {
    const body: { [name: string]: unknown } = {};
    if (options.reason) body.reason = options.reason;
    if (options.member) {
      body.member = options.member;
      body.epoch = options.epoch;
    }
    const out = await this.json("POST", this.topicPath("/consumers/" + encodeURIComponent(group) + "/nack"), body);
    return Number(out.dlq_offset);
  }

  async acquireLease(group: string, member: string, ttl = ""): Promise<Lease> {
    const body: { [name: string]: unknown } = { member };
    if (ttl) body.ttl = ttl;
    return (await this.json("POST", this.topicPath("/consumers/" + encodeURIComponent(group) + "/lease"), body)) as unknown as Lease;
  }

  async commit(group: string, offset: number, member = "", epoch?: number): Promise<void> {
    const body: { [name: string]: unknown } = { offset };
    if (member) {
      body.member = member;
      body.epoch = epoch;
    }
    await this.json("PUT", this.topicPath("/consumers/" + encodeURIComponent(group) + "/offset"), body);
  }

  private topicPath(path: string): string {
    if (!this.topic) return path;
    return "/topics/" + encodeURIComponent(this.topic) + path;
  }

  private async json(method: string, path: string, body?: unknown, headers: { [name: string]: string } = {}): Promise<{ [name: string]: unknown }> {
    const init: RequestInit = { method, headers: { ...headers } };
    if (body !== undefined) {
      (init.headers as { [name: string]: string })["Content-Type"] = "application/json";
      init.body = JSON.stringify(body);
    }
    if (this.apiKey) (init.headers as { [name: string]: string })["Authorization"] = "Bearer " + this.apiKey;
    const response = await fetch(this.baseUrl + path, init);
    const text = await response.text();
    if (!response.ok) {
      let message = text;
      try {
        message = JSON.parse(text).error ?? text;
      } catch {
        // keep the raw body
      }
      throw new APIError(response.status, message);
    }
    return text ? JSON.parse(text) : {};
  }
}

interface RawRecord {
  offset: number;
  timestamp: string;
  value: string;
  key?: string;
  headers?: { [name: string]: string };
}

function inputOf(value: Uint8Array, key?: string, headers?: { [name: string]: string }): { [name: string]: unknown } {
  const record: { [name: string]: unknown } = { value: bytesToBase64(value) };
  if (key) record.key = key;
  if (headers) record.headers = headers;
  return record;
}

function recordOf(raw: RawRecord): Record {
  return {
    offset: raw.offset,
    timestamp: raw.timestamp,
    value: base64ToBytes(raw.value),
    key: raw.key,
    headers: raw.headers,
  };
}

function bytesToBase64(value: Uint8Array): string {
  let text = "";
  for (const byte of value) text += String.fromCharCode(byte);
  return btoa(text);
}

function base64ToBytes(value: string): Uint8Array {
  const text = atob(value);
  const out = new Uint8Array(text.length);
  for (let i = 0; i < text.length; i++) out[i] = text.charCodeAt(i);
  return out;
}
