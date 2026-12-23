"""Loopback experiment: implements the measured read paths, not a deployable backend."""

import asyncio
import hmac
import os
import time
from datetime import datetime, timezone
from pathlib import Path
from urllib.parse import parse_qs

import asyncpg
import orjson
import redis.asyncio as redis
import uvicorn
from upload_read import PublicReads

DSN = "postgres://postgres:local-bench@127.0.0.1:35432/languagebench"
CATALOG = (
    Path(__file__).resolve().parents[2] / "internal/modules/usersponsor/catalog.json"
).read_bytes()
TOKEN = "local-fixture-only"


def error(status, message):
    return status, {"status": status, "message": message}


async def health():
    dependencies = {}
    for name, ping in (
        ("postgresql", lambda: db.execute("SELECT 1")),
        ("redis", kv.ping),
        ("game_data", lambda: game.execute("SELECT 1")),
    ):
        try:
            async with asyncio.timeout(2):
                await ping()
            dependencies[name] = {"status": "up"}
        except (OSError, TimeoutError, asyncpg.PostgresError, redis.RedisError):
            dependencies[name] = {"status": "down"}
    ok = all(v["status"] == "up" for v in dependencies.values())
    return 200 if ok else 503, {
        "time": int(time.time()),
        "status": "ok" if ok else "unhealthy",
        "suiteRestorer": {"loadedRegions": 0, "failedRegions": {}},
        "dependencies": dependencies,
    }


async def frame(server, gid, headers):
    async with config_lock:
        raw = await kv.get("haruki:config:runtime")
        cfg = (
            orjson.loads(raw)
            if raw
            else {"privateApiToken": TOKEN, "privateApiUserAgent": "bench"}
        )
    if not cfg.get("privateApiToken"):
        return error(500, "private api token is not configured")
    if not hmac.compare_digest(
        headers.get(b"authorization", b""), cfg["privateApiToken"].encode()
    ):
        return error(401, "unauthorized token")
    if cfg["privateApiUserAgent"].encode() not in headers.get(b"user-agent", b""):
        return error(401, "unauthorized user agent")
    async with asyncio.timeout(2):
        binding = await db.fetchrow(
            """SELECT * FROM game_account_bindings b
            WHERE b.server=$1 AND b.game_user_id=$2 AND b.verified AND b.sponsor_frame_id IS NOT NULL
            AND b.user_game_account_bindings IN (SELECT id FROM users WHERE NOT banned) LIMIT 2""",
            server,
            gid,
        )
        selection = None
        if binding:
            u = await db.fetchrow(
                "SELECT * FROM users WHERE id=$1", binding["user_game_account_bindings"]
            )
            rows = (
                await db.fetch(
                    "SELECT * FROM sponsors WHERE afdian_user_id=$1",
                    u["afdian_user_id"],
                )
                if u["afdian_user_id"]
                else []
            )
            eligible = (
                (bool(rows) or u["sponsor_access_override"] == "granted")
                and u["sponsor_access_override"] != "blocked"
                and not u["banned"]
            )
            if eligible:
                for f in orjson.loads(CATALOG):  # Go also decodes the catalog per hit
                    if f["id"] == binding["sponsor_frame_id"]:
                        selection = {k: f[k] for k in ("id", "horizontal", "vertical")}
                        break
        return 200, {"frame": selection}


def stamp(dt):
    return dt.astimezone(timezone.utc).isoformat().replace("+00:00", "Z")


async def tickets(uid, headers, params):
    if not hmac.compare_digest(
        headers.get(b"x-bench-proxy", b"").strip(), TOKEN.encode()
    ):
        return error(401, "missing auth proxy identity")
    subject = headers.get(b"x-kratos-identity-id", b"").strip().decode()
    if not subject:
        return error(401, "invalid token")
    u = await db.fetchrow(
        "SELECT id,name,email,kratos_identity_id FROM users WHERE kratos_identity_id=$1 LIMIT 2",
        subject,
    )
    if not u:
        return error(401, "invalid user session")
    if headers.get(b"x-user-id", b"").strip() not in (b"", u["id"].encode()):
        return error(401, "invalid token")
    if u["id"] != uid:
        return error(401, "user ID mismatch")
    ban = await db.fetchrow(
        "SELECT id,banned,ban_reason FROM users WHERE id=$1 LIMIT 2", uid
    )
    if ban["banned"]:
        return error(
            403,
            "Your account has been banned"
            + (": " + ban["ban_reason"] if ban["ban_reason"] else ""),
        )
    args = [uid]
    where = " WHERE creator_user_id=$1"
    status = params.get("status", [""])[0].strip().lower()
    if status:
        if status not in (
            "open",
            "closed",
            "pending_user",
            "pending_admin",
            "resolved",
        ):
            return error(400, "invalid status")
        where += " AND status=$2"
        args.append(status)
    numbers = []
    for key, default in (("page", 1), ("page_size", 20)):
        try:
            n = int(params.get(key, [""])[0].strip() or default)
        except ValueError:
            return error(400, key + " must be an integer")
        if n <= 0:
            return error(400, key + " must be greater than 0")
        numbers.append(n)
    page, size = numbers
    if size > 100:
        return error(400, "page_size exceeds max allowed size")
    total = await db.fetchval("SELECT count(*) FROM tickets" + where, *args)
    rows = await db.fetch(
        "SELECT * FROM tickets"
        + where
        + " ORDER BY updated_at DESC,id DESC"
        + f" LIMIT ${len(args) + 1} OFFSET ${len(args) + 2}",
        *args,
        size,
        (page - 1) * size,
    )
    items = []
    for r in rows:
        item = dict(
            ticketId=r["ticket_id"],
            subject=r["subject"],
            priority=r["priority"],
            status=r["status"],
            createdAt=stamp(r["created_at"]),
            updatedAt=stamp(r["updated_at"]),
        )
        for field, key in (
            ("category", "category"),
            ("assignee_admin_id", "assigneeAdminId"),
            ("closed_at", "closedAt"),
        ):
            if r[field]:
                item[key] = stamp(r[field]) if field == "closed_at" else r[field]
        items.append(item)
    pages = (total + size - 1) // size
    return 200, dict(
        status=200,
        message="success",
        updatedData=dict(
            generatedAt=stamp(datetime.now(timezone.utc)),
            page=page,
            pageSize=size,
            total=total,
            totalPages=pages,
            hasMore=page < pages,
            items=items,
        ),
    )


async def readonly_reset(conn):
    # Exclusive pools for SELECT/PING; no transaction or mutable session state.
    pass


async def main():
    global db, game, kv, config_lock
    db, game = [
        await asyncpg.create_pool(
            DSN,
            min_size=16,
            max_size=16,
            reset=readonly_reset,
            statement_cache_size=int(os.environ.get("BENCH_STATEMENT_CACHE", "100")),
        )
        for _ in range(2)
    ]
    kv = redis.Redis(port=36379, max_connections=16)
    config_lock = asyncio.Lock()
    public_reads = PublicReads(
        db,
        game,
        kv,
        config_lock,
        orjson.loads(Path(__file__).with_name("public-config.json").read_bytes())["publicApiAllowedKeys"],
        orjson.loads(os.environ.get("BENCH_HARVEST_SCHEMAS", "{}")),
    )

    async def app(scope, receive, send):
        parts = scope["path"].strip("/").split("/")
        headers = dict(scope["headers"])
        extra_headers = []
        prefix = [s.lower() for s in parts[:-3]]
        if scope["method"] == "GET" and prefix in (["public"], ["api", "public"]):
            query = parse_qs(scope["query_string"].decode(), keep_blank_values=True)
            code, body, headers_out = await public_reads.read(
                *parts[-3:],
                query.get("key", [""])[0],
                query.get("known_upload_time", [""])[0],
                headers.get(b"accept-encoding", b"").decode("latin1"),
            )
            await send(
                {
                    "type": "http.response.start",
                    "status": code,
                    "headers": headers_out
                    + (
                        []
                        if code == 304
                        else [(b"content-length", str(len(body)).encode())]
                    ),
                }
            )
            await send({"type": "http.response.body", "body": body})
            return
        if scope["method"] != "GET":
            result = error(405, "method not allowed")
        elif parts == ["api", "health"]:
            result = await health()
        elif len(parts) == 5 and parts[:3] == ["api", "private", "game-frame"]:
            result = await frame(*parts[3:], headers)
        elif len(parts) == 4 and parts[:2] == ["api", "user"] and parts[3] == "tickets":
            result = await tickets(
                parts[2], headers, parse_qs(scope["query_string"].decode())
            )
        else:
            result = error(404, "not found")
        body = result[1] if isinstance(result[1], bytes) else orjson.dumps(result[1])
        await send(
            {
                "type": "http.response.start",
                "status": result[0],
                "headers": [
                    *extra_headers,
                    (b"content-type", b"application/json"),
                    (b"content-length", str(len(body)).encode()),
                ],
            }
        )
        await send({"type": "http.response.body", "body": body})

    try:
        await uvicorn.Server(
            uvicorn.Config(
                app,
                host="127.0.0.1",
                port=int(os.environ.get("BENCH_PY_PORT", "38082")),
                http="httptools",
                lifespan="off",
                access_log=False,
            )
        ).serve()
    finally:
        await kv.aclose()
        await asyncio.gather(db.close(), game.close())


if __name__ == "__main__":
    import uvloop

    uvloop.run(main())
