"""Compare independent cold + warm GETs. Run only against this disposable fixture."""

import asyncio
import gzip
import http.client
import json
from urllib.parse import urlencode

import asyncpg
import redis.asyncio as redis
import zstandard as zstd
from python_api import DSN

PORTS = (38081, 38082)
UID = "601"
STAMP = 1700000000
DEFAULT = ["userCards", "upload_time"]
KEYS = [
    "upload_time",
    "userCards",
    "userGamedata",
    "userMusicResults",
    "compactUserMusicResults",
    "newField",
    "missing",
    "userMysekaiHarvestMaps",
]
CONFIG = "haruki:config:runtime"


def request(port, path, encoding="identity"):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
    try:
        conn.request("GET", path, headers={"Accept-Encoding": encoding})
        r = conn.getresponse()
        body = r.read()
        headers = tuple(
            r.getheader(h)
            for h in ("Content-Type", "Content-Encoding", "Vary", "X-Upload-Time")
        )
        if headers[1] == "gzip":
            body = gzip.decompress(body)
        elif headers[1] == "zstd":
            body = zstd.ZstdDecompressor().decompress(body)
        return r.status, headers, json.loads(body) if body else None
    finally:
        conn.close()


async def clear(kv):
    # Only remove this experiment's namespace on its own Redis port.
    keys = await kv.keys("game_data:*")
    if keys:
        await kv.delete(*keys)


async def cache_snapshot(kv):
    keys = await kv.keys("game_data:*")
    return {key: (await kv.ttl(key)) for key in keys}


async def check(kv, path, status, encoding="identity", setup=None, assertion=None):
    pairs = []
    for port in PORTS:
        await clear(kv)
        if setup:
            await setup(kv)
        responses = [request(port, path, encoding) for _ in range(2)]
        pairs.append((responses, await cache_snapshot(kv)))
    (a, ak), (b, bk) = pairs
    assert a == b and a[0][0] == a[1][0] == status, (
        path,
        encoding,
        str(a)[:500],
        str(b)[:500],
    )
    assert ak.keys() == bk.keys() and all(abs(ak[k] - bk[k]) <= 1 for k in ak), (
        path,
        ak,
        bk,
    )
    if assertion:
        assert assertion(a[0][2]), (path, a[0][2])
    print(status, path, encoding)


async def fixtures(conn):
    await conn.execute("""
    INSERT INTO game_account_bindings(server,game_user_id,user_game_account_bindings,verified,suite,mysekai)
    SELECT region,'601','u1',true,'{"allowPublicApi":true}','{"allowPublicApi":true}'
    FROM unnest(ARRAY['jp','en','tw','kr','cn']) region ON CONFLICT DO NOTHING;
    INSERT INTO game_suite(user_id,server,upload_time,user_cards_j,user_music_results_j,user_gamedata_j,user_mysekai_harvest_maps_j,extra)
    SELECT 601,r,1700000000,'[{"foo":123}]','{"enums":{"difficulty":["easy","hard"]},"difficulty":[1,0,8],"score":[9007199254740993,2,3]}',
    '{"userId":9007199254740993,"rank":4,"secret":"must not leak"}','[[7,[],[],42]]','{"newField":{"future":[1,2]}}'
    FROM generate_series(1,5) r ON CONFLICT DO NOTHING;
    INSERT INTO game_mysekai(user_id,server,upload_time,r_user_mysekai_harvest_maps_j,extra)
    SELECT 601,r,1700000000,'[[7,[],[],42]]','{"newField":false,"userGamedata":{"userId":9007199254740993,"secret":5},"updatedResources":{"futureChild":{"a":1}}}'
    FROM generate_series(1,5) r ON CONFLICT DO NOTHING;
    """)


async def raced_upload(conn, kv):
    """Hold the payload read in PG; move the stamp before the leader can write."""
    observer = await asyncpg.connect(DSN)
    path = "/public/jp/mysekai/601"
    expected = None
    try:
        for port in PORTS:
            await clear(kv)
            await kv.set("game_data:stamp:jp:mysekai:601", STAMP)
            results = []
            async with conn.transaction():
                await conn.execute("LOCK TABLE game_mysekai IN ACCESS EXCLUSIVE MODE")
                for _ in range(12):
                    results.append(
                        asyncio.create_task(asyncio.to_thread(request, port, path))
                    )
                for _ in range(100):
                    waiting = await observer.fetchval(
                        """SELECT count(*) FROM pg_locks WHERE relation='game_mysekai'::regclass AND NOT granted AND mode='AccessShareLock'"""
                    )
                    if waiting:
                        break
                    await asyncio.sleep(0.01)
                assert waiting == 1, ("missing coalesced read", port, waiting)
                await asyncio.sleep(0.05)
                waiting = await observer.fetchval(
                    """SELECT count(*) FROM pg_locks WHERE relation='game_mysekai'::regclass AND NOT granted AND mode='AccessShareLock'"""
                )
                assert waiting == 1, ("duplicate materializations", port, waiting)
                await conn.execute(
                    "UPDATE game_mysekai SET upload_time=$1 WHERE user_id=601 AND server=1",
                    STAMP + 1,
                )
            batch = await asyncio.gather(*results)
            assert all(
                b == batch[0] and b[0] == 200 and b[2]["upload_time"] == STAMP + 1
                for b in batch
            )
            assert not await kv.keys("game_data:public:jp:mysekai:601:*")
            if expected is not None:
                assert expected == batch[0]
            expected = batch[0]
            await conn.execute(
                "UPDATE game_mysekai SET upload_time=$1 WHERE user_id=601 AND server=1",
                STAMP,
            )
        print("200 concurrent shared read and stamp write fence")
    finally:
        await conn.execute(
            "UPDATE game_mysekai SET upload_time=$1 WHERE user_id=601 AND server=1",
            STAMP,
        )
        await observer.close()


async def main():
    conn = await asyncpg.connect(DSN)
    kv = redis.Redis(port=36379)

    async def config(keys):
        await kv.set(CONFIG, json.dumps({"publicApiAllowedKeys": keys}))

    try:
        await fixtures(conn)
        await config(KEYS)
        for region in ("jp", "en", "tw", "kr", "cn"):
            for kind in ("suite", "mysekai"):
                path = f"/api/public/{region}/{kind}/{UID}"
                await check(kv, path, 200)
        for kind in ("suite", "mysekai"):
            path = f"/public/cn/{kind}/601"
            for raw in [
                "upload_time",
                "userGamedata",
                "upload_time,userGamedata",
                "newField",
                "newField,missing",
                "missing",
                "userGamedata,userGamedata",
                "notAllowed",
                "x.$",
                " x ",
            ]:
                expected = (
                    200
                    if raw
                    in [
                        "upload_time",
                        "userGamedata",
                        "upload_time,userGamedata",
                        "newField",
                        "newField,missing",
                        "userGamedata,userGamedata",
                    ]
                    else 404
                )
                await check(kv, path + "?" + urlencode({"key": raw}), expected)
            for enc in ("gzip", "gzip;q=0", "*", "br, GZip;q=0.1", "*;q=1,gzip;q=0"):
                await check(kv, path, 200, enc)
            for known, raw, code in [
                (str(STAMP), "", 304),
                (str(STAMP), "upload_time,newField", 304),
                (str(STAMP), "newField", 200),
                (str(STAMP), "upload_time,x.$", 404),
                ("15", "", 200),
                ("abc", "", 200),
            ]:
                await check(
                    kv,
                    path + "?" + urlencode({"known_upload_time": known, "key": raw}),
                    code,
                )
            for id_text in (
                "513",
                "999",
                "abc",
                "9223372036854775808",
                "-1",
                "+601",
                "0601",
            ):
                await check(kv, f"/public/jp/{kind}/{id_text}", 404)
        for k in ("userMusicResults", "compactUserMusicResults"):
            await check(
                kv,
                "/public/jp/suite/601?key=" + k,
                200,
                assertion=lambda x: (
                    x[0]["difficulty"] == "hard"
                    and x[0]["score"] == 9007199254740993
                    and x[2]["difficulty"] is None
                ),
            )
        await check(
            kv,
            "/public/cn/mysekai/601?key=updatedResources",
            200,
            assertion=lambda x: (
                x["updatedResources"]["userMysekaiHarvestMaps"][0]["_msgpackExtra"]
                == [42]
            ),
        )
        await check(
            kv,
            "/public/tw/mysekai/601?key=_id",
            200,
            assertion=lambda x: x["_idString"] == "601",
        )
        await check(
            kv,
            "/public/jp/suite/601?key=userGamedata",
            200,
            assertion=lambda x: x == {"userId": 9007199254740993, "rank": 4},
        )
        await config(["newField"])
        await check(
            kv,
            "/public/jp/suite/601?known_upload_time=1700000000",
            200,
            assertion=lambda x: list(x) == ["newField"],
        )
        await config([])
        await check(kv, "/public/jp/suite/601", 404)
        await config(KEYS)
        # Authorization fails before consulting any warm response or version.
        for change, restore in [
            (
                "UPDATE users SET banned=true WHERE id='u1'",
                "UPDATE users SET banned=false WHERE id='u1'",
            ),
            (
                "UPDATE game_account_bindings SET verified=false WHERE game_user_id='601'",
                "UPDATE game_account_bindings SET verified=true WHERE game_user_id='601'",
            ),
        ]:
            await conn.execute(change)
            try:
                for kind in ("suite", "mysekai"):
                    await check(
                        kv, f"/public/jp/{kind}/601?known_upload_time=1700000000", 404
                    )
            finally:
                await conn.execute(restore)
        await conn.execute(
            "UPDATE game_suite SET user_mysekai_harvest_maps_j='[[\"bad-id\",[],[]]]' WHERE user_id=601 AND server=5"
        )
        try:
            await check(kv, "/public/cn/suite/601?key=userMysekaiHarvestMaps", 404)
            await check(
                kv, "/public/cn/suite/601?key=userMysekaiHarvestMaps,upload_time", 500
            )
        finally:
            await conn.execute(
                "UPDATE game_suite SET user_mysekai_harvest_maps_j='[[7,[],[],42]]' WHERE user_id=601 AND server=5"
            )
        await conn.execute(
            "UPDATE game_suite SET upload_time=NULL WHERE user_id=601 AND server=1"
        )
        try:
            await check(kv, "/public/jp/suite/601?known_upload_time=1700000000", 200)
        finally:
            await conn.execute(
                "UPDATE game_suite SET upload_time=1700000000 WHERE user_id=601 AND server=1"
            )
        # Warm a fallback version; temporarily hide the game table only in this
        # private test DB. A stale stamp can serve cached data but never a 304.
        path = "/public/jp/mysekai/601?known_upload_time=1700000000"
        key = b"game_data:public:jp:mysekai:601:query=none:v2=1700000000"

        async def fallback(kv):
            await kv.set("game_data:stamplast:jp:mysekai:601", STAMP)
            await kv.set(key, gzip.compress(b'{"offline":true}'))

        await conn.execute(
            "ALTER TABLE game_mysekai RENAME TO parity_temporarily_hidden"
        )
        try:
            await check(
                kv,
                path,
                200,
                setup=fallback,
                assertion=lambda x: x == {"offline": True},
            )
            await check(kv, path, 500)
        finally:
            await conn.execute(
                "ALTER TABLE parity_temporarily_hidden RENAME TO game_mysekai"
            )
        await raced_upload(conn, kv)
        # Legacy encodings and a corrupt cached entry. A decode failure rematerializes.
        for encoding, payload in [
            ("identity", b'{"legacy":true}'),
            ("identity", zstd.ZstdCompressor().compress(b'{"legacy":true}')),
            ("zstd", zstd.ZstdCompressor().compress(b'{"legacy":true}')),
            ("identity", b"\x1f\x8bcorrupt"),
        ]:

            async def legacy(kv, payload=payload):
                await kv.set("game_data:stamp:jp:mysekai:601", STAMP)
                await kv.set(key, payload)

            await check(kv, "/public/jp/mysekai/601", 200, encoding, legacy)
    finally:
        await config(DEFAULT)
        await clear(kv)
        await kv.aclose()
        await conn.close()


if __name__ == "__main__":
    asyncio.run(main())
