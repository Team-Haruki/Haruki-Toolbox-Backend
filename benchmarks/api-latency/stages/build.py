"""Run from repo root: python3 benchmarks/api-latency/stages/build.py OUTPUT_BINARY."""
import json
import shutil
import subprocess
import sys
from pathlib import Path
from tempfile import TemporaryDirectory

root = Path.cwd()
patch = Path(__file__).with_name("go.patch").resolve()
with TemporaryDirectory() as temporary:
    dest = Path(temporary)
    files = [line[6:] for line in patch.read_text().splitlines() if line.startswith("--- a/")]
    overlay = {}
    for name in files:
        (dest / name).parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(root / name, dest / name)
        overlay[str(root / name)] = str(dest / name)
    subprocess.run(["patch", "-p1", "-i", str(patch)], cwd=dest, check=True)
    mapping = dest / "overlay.json"
    mapping.write_text(json.dumps({"Replace": overlay}))
    subprocess.run(["go", "build", "-overlay", str(mapping), "-o", sys.argv[1],
                    "./benchmarks/api-latency"], check=True)
