"""Launch the instrumented benchmark Python server from the repository root."""
from contextvars import ContextVar
from functools import wraps
from pathlib import Path
import sys
from time import perf_counter_ns

import asyncpg
import redis.asyncio as redis
from redis.asyncio.client import Pipeline
import uvloop

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import game_render
import python_api
import upload_read

# The benchmark has a single event loop. This clock advances only during
# synchronous transform and gzip calls. An await cannot run its own synchronous
# work, so a clock delta during that await belongs to *other* requests.
current = ContextVar("stage_sample", default=None)
busy_ns = 0


def sync_stage(function, name):
    @wraps(function)
    def measured(*args, **kwargs):
        global busy_ns
        start = perf_counter_ns()
        try:
            return function(*args, **kwargs)
        finally:
            elapsed = perf_counter_ns() - start
            busy_ns += elapsed
            sample = current.get()
            if sample is not None:
                sample[name] += elapsed
    return measured


def async_stage(owner, method, name):
    function = getattr(owner, method)

    @wraps(function)
    async def measured(*args, **kwargs):
        sample = current.get()
        if sample is None:
            return await function(*args, **kwargs)
        start, before = perf_counter_ns(), busy_ns
        try:
            return await function(*args, **kwargs)
        finally:
            sample[name] += perf_counter_ns() - start
            sample[name + "_overlap"] += busy_ns - before
    setattr(owner, method, measured)


def install():
    game_render.expand = sync_stage(game_render.expand, "transform")
    upload_read.Harvest.restore = sync_stage(upload_read.Harvest.restore, "transform")
    upload_read.gzip.compress = sync_stage(upload_read.gzip.compress, "gzip")
    for method in ("fetchrow", "fetchval"):
        async_stage(asyncpg.Pool, method, "db")
    # A pipeline queues SET synchronously. Time its EXEC as one write.
    queue_set = Pipeline.set
    async_stage(redis.Redis, "set", "write")
    Pipeline.set = queue_set
    async_stage(Pipeline, "execute", "write")

    original = upload_read.PublicReads.read

    @wraps(original)
    async def read(*args, **kwargs):
        sample = dict.fromkeys(("db", "transform", "gzip", "write", "db_overlap", "write_overlap"), 0)
        token = current.set(sample)
        start, before = perf_counter_ns(), busy_ns
        try:
            code, body, headers = await original(*args, **kwargs)
            total = perf_counter_ns() - start
            other_busy = busy_ns - before - sample["transform"] - sample["gzip"]
            fields = (sample["db"], sample["transform"], sample["gzip"], sample["write"],
                      total, other_busy, sample["db_overlap"], sample["write_overlap"])
            return code, body, [*headers, (b"x-bench-stages", ",".join(map(str, fields)).encode())]
        finally:
            current.reset(token)
    upload_read.PublicReads.read = read


if __name__ == "__main__":
    install()
    uvloop.run(python_api.main())
