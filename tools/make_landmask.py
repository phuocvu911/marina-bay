#!/usr/bin/env python3
"""Builds geodata/landmask.png: where an asset is allowed to be (white) and
the no-go sea (black), 1 pixel = ~1 m, covering exactly mapBounds (geo.go).

Inputs:
  - the City of Helsinki sea-area layer avoindata:Maavesi_merialue (fetched
    from the open WMS for the same bbox), for the shoreline;
  - static/hsk_aerial_2026.jpg, to carve piers and pontoons back out of the
    sea: the sea layer counts them as water since they float, but assets can
    be on them. Inside the sea area, any pixel noticeably brighter than the
    dark water is treated as pier/pontoon (moored boats come along too,
    which is harmless: they're right next to the piers).

Re-run after changing mapBounds or the aerial photo:
  python3 tools/make_landmask.py
Needs Pillow.
"""
import io
import os
import urllib.request

from PIL import Image, ImageFilter

NORTH, SOUTH, WEST, EAST = 60.1558, 60.1490, 24.8870, 24.8965  # keep in sync with geo.go
W, H = 528, 756  # ~1 m per pixel
BRIGHT = 75      # mean RGB above this inside the sea = pier/pontoon/boat
MIN_LAND_PATCH_M2 = 150  # smaller unconnected land patches are boats, not piers

here = os.path.dirname(os.path.abspath(__file__))
root = os.path.dirname(here)

url = ("https://kartta.hel.fi/ws/geoserver/avoindata/wms?service=WMS&version=1.3.0"
       "&request=GetMap&layers=avoindata:Maavesi_merialue&styles=&crs=EPSG:4326"
       f"&bbox={SOUTH},{WEST},{NORTH},{EAST}&width={W}&height={H}"
       "&format=image/png&transparent=true")
sea = Image.open(io.BytesIO(urllib.request.urlopen(url, timeout=60).read())).convert("RGBA")

photo = Image.open(os.path.join(root, "static", "hsk_aerial_2026.jpg")).convert("L")
# Area-average down to ~1 m so a 2-3 m pier still stands out from the water.
photo = photo.resize((W, H), Image.BOX)

sp, pp = sea.load(), photo.load()
mask = Image.new("L", (W, H), 255)
mp = mask.load()
for y in range(H):
    for x in range(W):
        if sp[x, y][3] > 0 and pp[x, y] < BRIGHT:
            mp[x, y] = 0  # sea
# Close 1 px gaps along piers, and drop isolated bright specks (glints, buoys)
# out in open water.
mask = mask.filter(ImageFilter.MaxFilter(3)).filter(ImageFilter.MinFilter(3))
mask = mask.filter(ImageFilter.MinFilter(3)).filter(ImageFilter.MaxFilter(3))
mask = mask.point(lambda v: 255 if v >= 128 else 0)

# Drop small isolated "land" patches: boats on moorings or buoys out in the
# water, which aren't anywhere an asset can be (and move between photos).
# Anything connected to a pier, pontoon or the shore is kept.
px = mask.load()
seen = bytearray(W * H)
removed = 0
for sy in range(H):
    for sx in range(W):
        if seen[sy * W + sx] or px[sx, sy] == 0:
            continue
        comp, stack = [], [(sx, sy)]
        seen[sy * W + sx] = 1
        while stack:
            x, y = stack.pop()
            comp.append((x, y))
            for nx, ny in ((x + 1, y), (x - 1, y), (x, y + 1), (x, y - 1)):
                if 0 <= nx < W and 0 <= ny < H and not seen[ny * W + nx] and px[nx, ny]:
                    seen[ny * W + nx] = 1
                    stack.append((nx, ny))
        if len(comp) < MIN_LAND_PATCH_M2:
            for x, y in comp:
                px[x, y] = 0
            removed += 1
print("removed", removed, "isolated patches")
mask = mask.convert("1")

out = os.path.join(root, "geodata", "landmask.png")
os.makedirs(os.path.dirname(out), exist_ok=True)
mask.save(out, optimize=True)
print("wrote", out)
