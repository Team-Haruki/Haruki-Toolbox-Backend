"""Python implementation of the public uploaded-data HTTP read path."""

import asyncio
import gzip
import hashlib
import re
import time
import zlib

import asyncpg
import orjson
import zstandard as zstd
from game_render import CATALOGS, INT, REGIONS, Row
from harvest import Harvest
from redis.exceptions import RedisError

WEEK = 7 * 86400
DB_ERRORS = (asyncpg.PostgresError, asyncpg.InterfaceError, OSError, TimeoutError)
CACHE_ERRORS = (RedisError, OSError, TimeoutError)
VARY = (b"vary", b"Accept-Encoding")
JSON = (b"content-type", b"application/json; charset=utf-8")


def failure(code, msg):
    return code, orjson.dumps({"status": code, "message": msg}), [JSON]


def int64(raw):
    if isinstance(raw, bytes):
        raw = raw.decode("ascii", errors="replace")
    if not raw or not INT.fullmatch(raw):
        return None
    try:
        n = int(raw)
    except ValueError:
        return None
    return n if -(1 << 63) <= n < 1 << 63 else None


def valid_keys(kind, raw, allowed):
    if not raw:
        return True
    if kind == "suite":
        return all(k == "userGamedata" or k in allowed for k in raw.split(","))
    return all(k.strip() and "." not in k and "$" not in k for k in raw.split(","))


def digest(keys):
    return hashlib.md5(",".join(keys).encode()).hexdigest()[:16]


def admits(header, coding):
    wildcard = False
    for member in header.split(","):
        name, *params = member.split(";")
        allowed = not any(
            re.fullmatch(r"q=\s*0(?:\.0*)?\s*", p.strip()) for p in params
        )
        if name.strip().lower() == coding:
            return allowed
        if name.strip() == "*" and coding == "gzip":
            wildcard = allowed
    return wildcard


def serve(body, header):
    headers = [JSON, VARY]
    coding = (
        "gzip"
        if body.startswith(b"\x1f\x8b")
        else "zstd"
        if body.startswith(b"\x28\xb5\x2f\xfd")
        else ""
    )
    if coding and admits(header, coding):
        headers.append((b"content-encoding", coding.encode()))
    elif coding == "gzip":
        body = gzip.decompress(body)
    elif coding == "zstd":
        with zstd.ZstdDecompressor(max_window_size=256 * 1024).stream_reader(
            body
        ) as reader:
            body = reader.read(256 * 1024 * 1024 + 1)
            if len(body) > 256 * 1024 * 1024:
                raise ValueError("oversized zstd entry")
    return 200, body, headers


class PublicReads:
    def __init__(self, db, game, kv, config_lock, initial_keys, schemas):
        self.db, self.game, self.kv, self.config_lock = db, game, kv, config_lock
        self.allowed = initial_keys
        self.harvest = {
            region: Harvest(path) for region, path in schemas.items() if path.strip()
        }
        self.flights = {}

    async def allowlist(self):
        async with self.config_lock:
            try:
                raw = await self.kv.get("haruki:config:runtime")
                if raw is not None:
                    keys = orjson.loads(raw).get("publicApiAllowedKeys") or []
                    if isinstance(keys, list) and all(isinstance(k, str) for k in keys):
                        self.allowed = keys
            except (*CACHE_ERRORS, ValueError, AttributeError):
                pass
            return self.allowed

    async def get(self, key):
        try:
            return await self.kv.get(key)
        except CACHE_ERRORS:
            return None

    async def live_stamp(self, kind, uid, region):
        table = CATALOGS[kind].table
        return (
            await self.game.fetchval(
                f'SELECT upload_time FROM "{table}" WHERE user_id=$1 AND server=$2',
                uid,
                REGIONS[region],
            )
            or 0
        )

    async def resolve_stamp(self, doc, kind, uid, region):
        memo, fallback = "game_data:stamp:" + doc, "game_data:stamplast:" + doc
        n = int64(await self.get(memo))
        if n is not None:
            return n, True
        try:
            n = await self.live_stamp(kind, uid, region)
        except DB_ERRORS:
            n = int64(await self.get(fallback))
            return n if n is not None else -1, False
        for key, ttl in [(memo, 60), (fallback, WEEK)]:
            try:
                await self.kv.set(key, n, ex=ttl)
            except CACHE_ERRORS:
                pass
        return n, True

    async def accessible(self, kind, region, uid_text):
        binding = await self.db.fetchrow(
            "SELECT * FROM game_account_bindings WHERE server=$1 AND game_user_id=$2 LIMIT 2",
            region,
            uid_text,
        )
        if not binding or not binding["user_game_account_bindings"]:
            return False
        owner = await self.db.fetchrow(
            "SELECT * FROM users WHERE id=$1", binding["user_game_account_bindings"]
        )
        return (
            owner
            and not owner["banned"]
            and binding["verified"]
            and (orjson.loads(binding[kind] or "{}") or {}).get("allowPublicApi")
            is True
        )

    async def read(self, region, kind, uid_text, raw, known, encoding):
        uid = int64(uid_text)
        if uid is None or region not in REGIONS or kind not in CATALOGS:
            return failure(404, "not found")
        deadline = asyncio.get_running_loop().time() + 3
        try:
            async with asyncio.timeout_at(deadline):
                permitted = await self.accessible(kind, region, uid_text)
        except (*DB_ERRORS, ValueError):
            return failure(500, "failed to query account binding")
        if not permitted:
            return failure(404, "not found")
        doc = f"{region}:{kind}:{uid}"
        try:
            async with asyncio.timeout_at(deadline):
                stamp, confirmed = await self.resolve_stamp(doc, kind, uid, region)
        except TimeoutError:
            stamp, confirmed = -1, False
        allowed = await self.allowlist() if kind == "suite" else []
        if (
            confirmed
            and stamp > 0
            and stamp == int64(known.strip())
            and stamp < int(time.time())
            and (not raw or "upload_time" in raw.split(","))
            and (kind != "suite" or "upload_time" in allowed)
            and valid_keys(kind, raw, allowed)
        ):
            return 304, b"", [VARY, (b"x-upload-time", str(stamp).encode())]
        key = ""
        if stamp > 0:
            hashed = (
                hashlib.sha256(("key=" + raw.strip()).encode()).hexdigest()
                if raw.strip()
                else "none"
            )
            key = f"game_data:public:{doc}:query={hashed}:v2={stamp}"
            if region in self.harvest:
                key += ":harvest=" + self.harvest[region].fingerprint + "-1"
            readkey = key + (":a=" + digest(allowed) if kind == "suite" else "")
            try:
                async with asyncio.timeout_at(deadline):
                    cached = await self.get(readkey)
            except TimeoutError:
                cached = None
            if cached is not None:
                try:
                    return serve(cached, encoding)
                except (OSError, EOFError, zlib.error, zstd.ZstdError, ValueError):
                    pass
        flight = (doc, raw)
        task = self.flights.get(flight)
        if task is None:
            task = asyncio.create_task(
                self.load(kind, region, uid, raw, key, doc, stamp)
            )
            self.flights[flight] = task
            task.add_done_callback(lambda t: self.finish(flight, t))
        try:
            body = await asyncio.shield(task)
            return (
                serve(body, encoding) if body is not None else failure(404, "not found")
            )
        except (*DB_ERRORS, ValueError, RecursionError):
            return failure(500, "failed to get user data")

    def finish(self, flight, task):
        self.flights.pop(flight, None)
        if not task.cancelled():
            task.exception()

    async def load(self, kind, region, uid, raw, key, doc, stamp):
        async with asyncio.timeout(3):
            allowed = await self.allowlist()
            if not valid_keys(kind, raw, allowed):
                return None
            keys = raw.split(",") if raw else allowed if kind == "suite" else []
            cat = CATALOGS[kind]
            cols = ",".join('"' + c + '"' for c in cat.columns(keys))
            record = await self.game.fetchrow(
                f'SELECT upload_time,{cols} FROM "{cat.table}" WHERE user_id=$1 AND server=$2',
                uid,
                REGIONS[region],
            )
            if not record:
                return None
            rendered = Row(cat, record, uid, region, self.harvest).render(
                kind, keys, bool(raw)
            )
            if rendered is None:
                return None
            encoded = rendered.encode()
            try:
                body = gzip.compress(encoded, compresslevel=1, mtime=0)
            except (OSError, zlib.error, OverflowError):
                body = encoded
        if key and stamp < int(time.time()):
            try:
                async with asyncio.timeout(2):
                    if stamp == await self.live_stamp(kind, uid, region):
                        if kind == "suite":
                            key += ":a=" + digest(allowed)
                        ttl = (
                            300 if time.time() - stamp < 180 else 21600 if raw else WEEK
                        )
                        idx = "game_data:idx:" + doc
                        async with self.kv.pipeline(transaction=True) as pipe:
                            await (
                                pipe.set(key, body, ex=ttl)
                                .sadd(idx, key)
                                .expire(idx, WEEK)
                                .execute()
                            )
            except (*CACHE_ERRORS, *DB_ERRORS):
                pass
        return body
