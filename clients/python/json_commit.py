"""Client for the json_commit HTTP API.

The shapes follow the server's OpenAPI document at ``/openapi.json``.
"""

from __future__ import annotations

import json
from dataclasses import dataclass
from typing import Any
from urllib.error import HTTPError
from urllib.parse import quote, urlencode
from urllib.request import Request, urlopen


class APIError(Exception):
    def __init__(self, status: int, message: str) -> None:
        super().__init__(f"{message} (HTTP {status})")
        self.status = status
        self.message = message


@dataclass
class Record:
    offset: int
    timestamp: str
    value: bytes
    key: str = ""
    headers: dict[str, str] | None = None


class Client:
    def __init__(self, base_url: str, api_key: str = "", topic: str = "") -> None:
        self.base_url = base_url.rstrip("/")
        self.api_key = api_key
        self.topic = topic

    def produce(
        self,
        value: bytes,
        key: str = "",
        headers: dict[str, str] | None = None,
        idempotency_key: str = "",
        expected_offset: int | None = None,
        expected_key_offset: int | None = None,
        new_key: bool = False,
    ) -> int:
        body: dict[str, Any] = {"record": _input(value, key, headers)}
        if expected_offset is not None:
            body["expected_offset"] = expected_offset
        if new_key:
            body["expected_key_offset"] = None
        elif expected_key_offset is not None:
            body["expected_key_offset"] = expected_key_offset
        extra = {"Idempotency-Key": idempotency_key} if idempotency_key else None
        out = self._json("POST", self._topic("/records"), body, extra)
        return int(out["offset"])

    def latest(self, key: str) -> Record:
        out = self._json("GET", self._topic("/records/latest") + "?" + urlencode({"key": key}))
        return _record(out["record"])

    def read_range(
        self,
        from_: str = "",
        key: str = "",
        key_prefix: str = "",
        header: str = "",
        group: str = "",
        limit: int = 0,
    ) -> tuple[list[Record], int]:
        query: dict[str, str] = {}
        if from_:
            query["from"] = from_
        if key:
            query["key"] = key
        if key_prefix:
            query["key_prefix"] = key_prefix
        if header:
            query["header"] = header
        if group:
            query["group"] = group
        if limit:
            query["limit"] = str(limit)
        path = self._topic("/records")
        if query:
            path += "?" + urlencode(query)
        out = self._json("GET", path)
        return [_record(item) for item in out["records"]], int(out["next_offset"])

    def nack(self, group: str, reason: str = "", member: str = "", epoch: int | None = None) -> int:
        body: dict[str, Any] = {}
        if reason:
            body["reason"] = reason
        if member:
            body["member"] = member
            body["epoch"] = epoch
        out = self._json("POST", self._topic(f"/consumers/{quote(group, safe='')}/nack"), body)
        return int(out["dlq_offset"])

    def acquire_lease(self, group: str, member: str, ttl: str = "") -> dict[str, Any]:
        body: dict[str, Any] = {"member": member}
        if ttl:
            body["ttl"] = ttl
        return self._json("POST", self._topic(f"/consumers/{quote(group, safe='')}/lease"), body)

    def commit(self, group: str, offset: int, member: str = "", epoch: int | None = None) -> None:
        body: dict[str, Any] = {"offset": offset}
        if member:
            body["member"] = member
            body["epoch"] = epoch
        self._json("PUT", self._topic(f"/consumers/{quote(group, safe='')}/offset"), body)

    def _topic(self, path: str) -> str:
        if not self.topic:
            return path
        return f"/topics/{quote(self.topic, safe='')}{path}"

    def _json(self, method: str, path: str, body: Any = None, headers: dict[str, str] | None = None) -> Any:
        data = None if body is None else json.dumps(body).encode()
        req = Request(self.base_url + path, data=data, method=method)
        if data is not None:
            req.add_header("Content-Type", "application/json")
        if self.api_key:
            req.add_header("Authorization", "Bearer " + self.api_key)
        for name, value in (headers or {}).items():
            if value:
                req.add_header(name, value)
        try:
            with urlopen(req) as resp:
                raw = resp.read()
        except HTTPError as exc:
            raw = exc.read()
            message = raw.decode(errors="replace")
            try:
                message = json.loads(raw).get("error", message)
            except json.JSONDecodeError:
                pass
            raise APIError(exc.code, message) from None
        if not raw:
            return None
        return json.loads(raw)


def _input(value: bytes, key: str, headers: dict[str, str] | None) -> dict[str, Any]:
    import base64

    record: dict[str, Any] = {"value": base64.b64encode(value).decode()}
    if key:
        record["key"] = key
    if headers:
        record["headers"] = headers
    return record


def _record(raw: dict[str, Any]) -> Record:
    import base64

    return Record(
        offset=int(raw["offset"]),
        timestamp=raw["timestamp"],
        value=base64.b64decode(raw["value"]),
        key=raw.get("key", ""),
        headers=raw.get("headers"),
    )
