#!/usr/bin/env python3
"""Usage: docker save <image> | check-image-layers.py

Fails if any file under /app is stored in more than one layer (a later chown or chmod copies
the whole file again) or is not owned by 1000:1000, the uid self-hosters' volumes belong to.
"""
import io
import json
import sys
import tarfile

image = tarfile.open(fileobj=io.BytesIO(sys.stdin.buffer.read()))
layers = json.load(image.extractfile("manifest.json"))[0]["Layers"]
seen, owner, bad = {}, {}, []
for n, name in enumerate(layers):
    for m in tarfile.open(fileobj=image.extractfile(name), mode="r:*"):
        path = m.name.lstrip("./")
        if path != "app" and not path.startswith("app/"):
            continue
        owner[path] = (m.uid, m.gid)  # the top layer's entry wins
        if m.isfile():
            if path in seen:
                bad.append(f"/{path} is stored in layers {seen[path]} and {n}")
            seen[path] = n
bad += [f"/{p} is owned by {u}:{g}, want 1000:1000" for p, (u, g) in owner.items() if (u, g) != (1000, 1000)]
if not seen:
    bad.append("no files under /app")
print("\n".join(bad) or f"{len(seen)} files under /app, each in one layer, owned by 1000:1000")
sys.exit(1 if bad else 0)
