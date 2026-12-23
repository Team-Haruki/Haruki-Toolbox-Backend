"""Catalog-driven public projections. Ordinary JSON columns stay raw through rendering."""

import functools
import json
import math
import re
from pathlib import Path

import orjson

ROOT = Path(__file__).resolve().parents[2]
REGIONS = {"jp": 1, "en": 2, "tw": 3, "kr": 4, "cn": 5}
META = {"server", "_id", "upload_time"}
MISSING = None  # SQL NULL/missing; JSON null is the string "null".
INT = re.compile(r"[+-]?[0-9]+\Z")
DECODER = json.JSONDecoder()


def object_text(items):
    return "{" + ",".join(orjson.dumps(k).decode() + ":" + v for k, v in items) + "}"


def raw_items(raw):
    """Split an object or array at member boundaries, preserving raw JSON literals."""
    s = raw.strip()
    if s == "null":
        return []
    obj = s.startswith("{")
    if not obj and not s.startswith("["):
        raise ValueError("expected container")
    end = "}" if obj else "]"
    pos = 1
    items = []
    while True:
        while s[pos].isspace():
            pos += 1
        if s[pos] == end:
            return items
        if obj:
            key, pos = DECODER.raw_decode(s, pos)
            while s[pos].isspace():
                pos += 1
            if s[pos] != ":":
                raise ValueError("invalid member")
            pos += 1
            while s[pos].isspace():
                pos += 1
        _, stop = DECODER.raw_decode(s, pos)
        value = s[pos:stop]
        items.append((key, value) if obj else value)
        pos = stop
        while s[pos].isspace():
            pos += 1
        if s[pos] == end:
            return items
        if s[pos] != ",":
            raise ValueError("invalid separator")
        pos += 1


def members(raw, strict=False):
    if raw is None or raw.strip() == "null":
        return {}
    if not raw.lstrip().startswith("{"):
        if strict:
            raise ValueError("expected object")
        return {}
    pairs = raw_items(raw)
    result = dict(pairs)
    if len(result) != len(pairs):
        if strict:
            raise ValueError("duplicate member")
        return {}
    return result


def compact_scalar(raw, depth=0):
    if depth > 256:
        raise ValueError("compact value exceeds nesting limit")
    if raw.startswith("{"):
        return object_text((k, compact_scalar(v, depth + 1)) for k, v in raw_items(raw))
    if raw.startswith("["):
        return (
            "[" + ",".join(compact_scalar(v, depth + 1) for v in raw_items(raw)) + "]"
        )
    return raw


def expand(raw):
    pairs = raw_items(raw)
    doc = dict(pairs)
    enum = "__ENUM__"
    if enum not in doc and doc.get("enums", "").startswith("{"):
        enum = "enums"
    enums = members(doc.get(enum))
    cols = []
    for k, v in pairs:
        if k == enum:
            continue
        vals = raw_items(v) if v.startswith("[") else []
        if k in enums:
            options = raw_items(enums[k]) if enums[k].startswith("[") else []
            vals = [
                options[int(i)]
                if INT.fullmatch(i) and len(i) <= 19 and 0 <= int(i) < len(options)
                else "null"
                for i in vals
            ]
        cols.append((k, vals))
    rows = (
        object_text((k, compact_scalar(vals[i])) for k, vals in cols)
        for i in range(min((len(v) for _, v in cols), default=0))
    )
    return "[" + ",".join(rows) + "]"


def id_string(raw):
    if raw is None:
        return None
    value = json.loads(raw)
    if isinstance(value, str):
        return value or None
    if type(value) is int and -(1 << 63) <= value < 1 << 63:
        return str(value)
    if type(value) in (float, int):
        try:
            num = float(value)
        except OverflowError:
            return None
        if math.isfinite(num) and num.is_integer():
            return format(num, ".0f")
    return None


def filter_user(raw, nested):
    fields = members(raw, strict=True)
    out = [
        (k, fields[k])
        for k in ("userId", "name", "deck", "exp", "totalExp", "coin", "rank")
        if k in fields
    ]
    derived = id_string(fields.get("userId")) if nested else None
    if derived is not None:
        out.append(("userIdString", orjson.dumps(derived).decode()))
    return object_text(out)


class Catalog:
    def __init__(self, kind):
        spec = orjson.loads(
            (
                ROOT / "utils/database/gamedata/catalog" / f"registry-{kind}.json"
            ).read_bytes()
        )
        self.table = spec["table"]
        self.parent = spec.get("flattenKey")
        self.entries = spec["entries"]
        self.by_key = {
            name: e for e in self.entries for name in [e["key"], *e.get("aliases", [])]
        }
        self.children = [
            e for e in self.entries if e.get("path") and e["path"] == self.parent
        ]

    def columns(self, keys):
        if not keys:
            return [e["column"] for e in self.entries] + ["extra"]
        selected = set()
        for key in keys:
            if key in META:
                continue
            if key in self.by_key:
                selected.add(self.by_key[key]["column"])
            elif key == self.parent:
                selected.update(e["column"] for e in self.children)
                selected.add("extra")
            else:
                selected.add("extra")
        return sorted(selected or {"extra"})


CATALOGS = {k: Catalog(k) for k in ("suite", "mysekai")}


class Row:
    def __init__(self, cat, row, uid, region, harvest):
        self.cat, self.row, self.uid, self.region, self.harvest = (
            cat,
            row,
            uid,
            region,
            harvest,
        )
        self.values = {}
        self.parent_value = None

    @functools.cached_property
    def extra(self):
        return members(self.row.get("extra"))

    def column(self, e):
        name = e["column"]
        raw = self.row.get(name)
        if raw is None:
            return MISSING
        if name in self.values:
            return self.values[name]
        if self.region in self.harvest and "userMysekaiHarvestMaps" in (
            e["key"],
            e.get("child"),
        ):
            raw = self.harvest[self.region].restore(raw)
        elif e["storage"] == "compact-json" and raw.lstrip().startswith("{"):
            raw = expand(raw)
        else:
            return raw
        self.values[name] = raw
        return raw

    def flattened(self):
        if self.parent_value is None:
            items = [
                (e["child"], v)
                for e in self.cat.children
                if (v := self.column(e)) is not None
            ]
            items.extend(members(self.extra.get(self.cat.parent)).items())
            self.parent_value = object_text(items) if items else None
        return self.parent_value

    def raw(self, k):
        if k == "_id":
            return str(self.uid)
        if k == "server":
            return orjson.dumps(self.region).decode()
        if k == "upload_time":
            return str(self.row[k]) if self.row[k] is not None else MISSING
        if k in self.cat.by_key:
            return self.column(self.cat.by_key[k])
        if k == self.cat.parent:
            return self.flattened()
        return self.extra.get(k)

    def has_any(self, keys):
        for k in keys:
            try:
                if self.raw(k) is not None:
                    return True
            except (ValueError, RecursionError):
                continue
        return False

    def served(self, k, nested):
        v = self.raw(k)
        if v is not None and k == "userGamedata":
            return filter_user(v, nested)
        return v

    def render(self, kind, keys, explicit):
        if (keys or kind == "suite") and not self.has_any(keys):
            return None
        if kind == "suite" and explicit and len(keys) == 1:
            k = keys[0]
            return self.served(k, False) or ("{}" if k == "userGamedata" else "[]")
        if kind == "mysekai" and not explicit:
            items = []
            if self.row["upload_time"] is not None:
                items.append(("upload_time", str(self.row["upload_time"])))
            children = []
            for e in self.cat.entries:
                if v := self.column(e):
                    if e.get("path"):
                        children.append((e["child"], v))
                    else:
                        items.append(
                            (
                                e["key"],
                                filter_user(v, True)
                                if e["key"] == "userGamedata"
                                else v,
                            )
                        )
            for k, v in self.extra.items():
                if k != self.cat.parent:
                    items.append(
                        (k, filter_user(v, True) if k == "userGamedata" else v)
                    )
            children.extend(members(self.extra.get(self.cat.parent)).items())
            if children:
                items.append((self.cat.parent, object_text(children)))
            return object_text(items)
        items = []
        for k in keys:
            v = self.served(k, True)
            if v is None:
                if kind == "suite" and k != "userGamedata":
                    items.append((k, "[]"))
                continue
            items.append((k, v))
            if kind == "mysekai" and k == "_id":
                items.append(("_idString", orjson.dumps(str(self.uid)).decode()))
        return object_text(items)
