"""Read per-request nanoseconds; emit marginal quantiles and paired near-P95 means in ms."""
import csv
import math
import sys
from collections import defaultdict
from statistics import mean

groups = defaultdict(list)
with open(sys.argv[1]) as source:
    for row in csv.DictReader(source):
        key = row["scenario"], int(row["concurrency"]), row["target"]
        values = {k: int(v) for k, v in row.items() if k not in {"scenario", "target"}}
        values["other"] = values["server"] - sum(values[k] for k in ("db", "transform", "gzip", "write"))
        values["outside"] = values["e2e"] - values["server"]
        assert min(values[k] for k in ("db", "transform", "gzip", "write", "other", "outside")) > 0, row
        if key[2] == "python":
            assert 0 <= values["db_overlap"] + values["write_overlap"] <= values["other_busy"] <= values["server"]
            assert key[1] != 1 or values["other_busy"] == 0
        groups[key].append(values)

assert len(groups) == 16
writer = csv.writer(sys.stdout, lineterminator="\n")
writer.writerow(("scenario", "concurrency", "target", "stage", "n", "p50_ms", "p95_ms", "p99_ms", "near_e2e_p95_mean_ms"))
for key, rows in sorted(groups.items()):
    assert len({(r["round"], r["id"]) for r in rows}) == len(rows) == 4096
    ordered = sorted(rows, key=lambda r: r["e2e"])
    nearby = ordered[int(len(rows)*.94):math.ceil(len(rows)*.96)]
    fields = ["e2e", "server", "db", "transform", "gzip", "write", "other", "outside"]
    if key[2] == "python":
        fields += ["other_busy", "db_overlap", "write_overlap"]
    for field in fields:
        durations = sorted(r[field] for r in rows)
        stats = [durations[math.ceil(p*len(rows))-1] for p in (.50, .95, .99)]
        stats.append(mean(r[field] for r in nearby))
        writer.writerow((*key, field, len(rows), *(f"{v/1e6:.4f}" for v in stats)))
