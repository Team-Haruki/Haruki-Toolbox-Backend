"""Read the region's Avro schema and restore positional harvest records."""

import hashlib
import json
import math
from pathlib import Path


class InvalidHarvest(ValueError):
    """Malformed game data, surfaced through the public read error mapping."""


class Number(str):
    """Original JSON number token, including exponent spelling."""


def encode_value(v):
    if isinstance(v, Number):
        return str(v)
    if isinstance(v, list):
        return "[" + ",".join(map(encode_value, v)) + "]"
    if isinstance(v, dict):
        return (
            "{"
            + ",".join(
                json.dumps(k, ensure_ascii=False) + ":" + encode_value(val)
                for k, val in v.items()
            )
            + "}"
        )
    return json.dumps(v, ensure_ascii=False, separators=(",", ":"))


def is_integer(v):
    return (
        isinstance(v, Number)
        and v.lstrip("-").isdigit()
        and len(v) <= 20
        and -(1 << 63) <= int(v) < 1 << 63
    )


class Harvest:
    def __init__(self, path):
        raw = Path(path).read_bytes()
        self.fingerprint = hashlib.sha256(raw).hexdigest()
        records = {}

        def collect(node, ns="", depth=0):
            if depth > 64:
                raise ValueError("schema nesting")
            if isinstance(node, list):
                for v in node:
                    collect(v, ns, depth + 1)
            if not isinstance(node, dict):
                return
            if node.get("type") == "record":
                name = node["name"]
                ns = node.get("namespace", ns)
                if "." in name:
                    ns = name.rpartition(".")[0]
                elif ns:
                    name = ns + "." + name
                if name in records:
                    raise ValueError("duplicate record")
                records[name] = (node, ns)
            for v in node.values():
                collect(v, ns, depth + 1)

        collect(json.loads(raw))

        def resolve(typ, ns):
            nullable = isinstance(typ, list)
            if nullable:
                if len(typ) != 2 or "null" not in typ:
                    raise ValueError("union")
                typ = next(v for v in typ if v != "null")
            if isinstance(typ, str):
                typ, ns = records.get(ns + "." + typ, records.get(typ, (typ, ns)))
            return typ, ns, nullable

        def compile_record(rec, ns, depth=0):
            if depth > 16:
                raise ValueError("recursive harvest schema")
            rec, ns, _ = resolve(rec, ns)
            ns = rec["name"].rpartition(".")[0] or rec.get("namespace", ns)
            fields = rec["fields"]
            defs = [None] * len(fields)
            names = set()
            for f in fields:
                name = f["name"]
                i = f["msgpack_key"]
                if (
                    type(i) != int
                    or not 0 <= i < len(fields)
                    or defs[i]
                    or not name
                    or name in names
                    or name == "_msgpackExtra"
                    or "." in name
                    or "$" in name
                ):
                    raise ValueError("invalid field")
                names.add(name)
                t, subns, nullable = resolve(f["type"], ns)
                if isinstance(t, dict) and t["type"] == "array":
                    t = compile_record(t["items"], subns, depth + 1)
                elif t not in ("string", "boolean", "int", "long", "float", "double"):
                    raise ValueError("invalid field type")
                defs[i] = (name, t, nullable)
            if not defs:
                raise ValueError("empty schema")
            return defs

        candidates = []
        for name, (rec, ns) in records.items():
            if name.split(".")[-1] == "SuiteUser":
                for f in rec["fields"]:
                    if f["name"] == "userMysekaiHarvestMaps":
                        arr, ns, _ = resolve(f["type"], ns)
                        candidates.append((arr["items"], ns))
        if not candidates:
            candidates = [
                v
                for k, v in records.items()
                if k.split(".")[-1] == "UserMysekaiHarvestMap"
            ]
        if len(candidates) != 1:
            raise ValueError("ambiguous or missing harvest schema")
        self.fields = compile_record(*candidates[0])

    def restore(self, raw):
        changed = False

        def array(rows, defs):
            nonlocal changed
            if rows is None:
                return None
            if not isinstance(rows, list):
                raise InvalidHarvest("expected harvest array")
            result = []
            for row in rows:
                if isinstance(row, dict):
                    for k, t, _ in defs:
                        if isinstance(t, list) and k in row:
                            row[k] = array(row[k], t)
                    result.append(row)
                    continue
                if not isinstance(row, list):
                    raise InvalidHarvest("invalid harvest record")
                changed = True
                out = {}
                for i, (k, t, opt) in enumerate(defs):
                    if i >= len(row):
                        if opt:
                            continue
                        raise ValueError("missing field")
                    v = row[i]
                    if v is None and opt:
                        out[k] = None
                    elif isinstance(t, list):
                        out[k] = array(v, t)
                    elif (
                        (t in ("int", "long") and is_integer(v))
                        or (
                            t in ("float", "double")
                            and isinstance(v, Number)
                            and math.isfinite(float(v))
                        )
                        or (t == "boolean" and type(v) == bool)
                        or (t == "string" and type(v) is str)
                    ):
                        out[k] = v
                    else:
                        raise ValueError("wrong harvest field type")
                if len(row) > len(defs):
                    out["_msgpackExtra"] = row[len(defs) :]
                result.append(out)
            return result

        result = array(
            json.loads(raw, parse_int=Number, parse_float=Number), self.fields
        )
        return encode_value(result) if changed else raw
