# HSK Asset Tracker

BLE asset tracking for Helsingfors Segelklubb. Assets carry Minew i3 iBeacons;
four Minew G1-E gateways POST what they hear to this server, which resolves
each asset to a **sector** of the marina (loudest-gateway-wins on smoothed
RSSI) plus an estimated position, and serves a phone-friendly search UI on a
georeferenced aerial map.

## Run

```sh
go run .                    # listens on :8080
go run . -addr :9000        # or LISTEN_ADDR=:9000
go run . -verbose           # log every beacon sighting
go test ./...
```

Go 1.22+, stdlib only — no dependencies, no build step.

## Configure

Both registries are hardcoded in `registry.go` — edit and redeploy.

`zones` is the list of gateways, one sector each:

```go
{Name: "clubhouse", MAC: "AC:23:3F:C2:6F:B8", Lat: 60.15164, Lon: 24.89147},
```

- `MAC` — the gateway's MAC. Case and separators don't matter: the label on a
  G1-E prints `AC:23:3F:C2:6F:B0` while the heartbeat sends `ac233fc26fb0`, so
  both are folded to the same key.
- `Lat, Lon` — where the gateway is mounted, WGS84 decimal degrees (long-press
  in a phone map app while standing at it). **Decimal degrees, not
  degrees-minutes**: a reading of `N 60° 09.088'` is `60 + 9.088/60 =
  60.151467`. Entering `60.09088` puts the gateway ~20 km off the map.
- `SectorM` (optional) — side of the square sector outline around the
  gateway, metres. Defaults to 60.

The map geometry (`X, Y, W, H, GwX, GwY`) is derived from `Lat/Lon` at
startup; don't set it by hand.

`assets` maps a beacon minor number to an asset name. Beacon MACs are not
stable; identity is the minor only. All beacons share `fleetUUID` (currently
the i3 factory UUID — change the constant when you program a custom UUID in
BeaconSET+).

Point each G1-E at `POST http://<server>/ingest` (HTTP, JSON mode).

## The map

`static/hsk_aerial_2026.jpg` is the City of Helsinki's 2026 aerial photo
(open data WMS layer `avoindata:Ortoilmakuva_2026_5cm`, CC BY 4.0, credited
under the map), fetched for an exact WGS84 box:

| corner | lat | lon |
|---|---|---|
| top-left | 60.1558 | 24.8870 |
| bottom-right | 60.1490 | 24.8965 |

That box is `mapBounds` in `geo.go` (also recorded in
`static/hsk_aerial_2026.json`). Because the image was requested in EPSG:4326,
pixel position is linear in lat/lon, so any coordinate maps onto it with plain
interpolation. To change the area, re-fetch with a new `bbox` and update
`mapBounds`, the `aspect-ratio` of `#floorplan` in `templates/index.html`, and
the JSON sidecar:

```
https://kartta.hel.fi/ws/geoserver/avoindata/wms?service=WMS&version=1.3.0&request=GetMap&layers=avoindata:Ortoilmakuva_2026_5cm&styles=&crs=EPSG:4326&bbox=<south>,<west>,<north>,<east>&width=<px>&height=<px>&format=image/jpeg
```

Position estimation works in **metres** (a local flat grid from the map's
top-left corner, `geo.go`), so RSSI-derived distances and gateway positions
share a unit.

Each asset's position is a **raw position through the robust filter**
(`robust.go`), drawn as an orange diamond and reported as `rob_x`/`rob_y`
(normalised map coordinates) and `rob_lat`/`rob_lon`:

1. **Trilateration** (`rawPosition` in `tracker.go`), from at least three
   gateways that heard the beacon recently **and within three seconds of one
   another**. A weighted nonlinear least-squares solve fits the actual range
   circles; it does not privilege a reference gateway.
2. **Robust filter**: points in the sea snapped to land (or dropped if far
   out), outliers rejected, median of the last 5 points, then a One Euro
   filter.

An asset's position is **live only while 3 or more gateways hear it**
(`minPosGateways`), their samples are synchronized, and the solve passes both
the geometry and range-residual gates. The API reports `rob_hdop`,
`rob_residual_m`, and `rob_snap_m`; lower is better. A non-zero snap means the
land mask moved the displayed point, so treat it as a warning rather than a
precision improvement. With fewer gateways, a stale solve, or a rejected
quality check, the last live position stays **faded** as a previous known
location. An asset that has never had a passing 3-gateway fix has no marker.

### Radio calibration

RSSI is not a distance sensor until it has been surveyed at this marina. The
server starts with the iBeacon's advertised `TxPower` (or `-59 dBm`) and a
default path-loss exponent of `2.5`; these are fallbacks, not site truth.

1. Put one beacon at surveyed points around each gateway, including 1 m and
   the distances at which tracking is expected to work.
2. Keep it still for at least a minute per point and download `/api/log` as
   CSV. It records raw RSSI, EMA, gateway measurement time, the reference RSSI
   and path-loss exponent used for every row.
3. Set a beacon's surveyed 1 m reading in `assetRadio`, and set each
   gateway's `RSSIOffsetDB` and `PathLossN` in `zones` (`registry.go`). Leave
   a value zero until it is measured; zero retains the safe default.
4. Repeat the same route and inspect `rob_residual_m` and `rob_hdop`. Improve
   anchor placement—not filtering—when HDOP is consistently high.

The current four anchors are physically close together, so no software can
produce a reliable position far outside their coverage. Add anchors around the
intended tracking area before treating a map pin as an operational location.

The only other smoothing is the per-gateway RSSI EMA (see Zone resolution
below), which feeds both the distances and the sector choice.

### Sea no-go zone

`geodata/landmask.png` (1 px ≈ 1 m over the map) marks where an asset can be:
land, quays, piers, pontoons and breakwaters. Open water is no-go. It's built
by `tools/make_landmask.py` from the City of Helsinki's official sea-area
layer (`avoindata:Maavesi_merialue`). That layer counts floating pontoons as
sea, so they're carved back out using the aerial photo, and isolated bright
patches out in the water (moored boats) are removed. The robust filter snaps
a point in the water to the nearest land if it's within 30 m (`seaSnapMaxM`),
drops it otherwise, and never displays a position in the water. Re-run the
script after changing `mapBounds` or the photo.

## Endpoints

- `POST /ingest` — G1-E payloads. Always answers 200 (parse errors are logged)
  so the gateway keeps sending.
- `GET /api/assets[?q=substr]` — per asset: name, minor, sector, proximity
  hint, smoothed RSSI, seconds since last seen, online flag, estimated
  position (map coordinates and lat/lon). `q` is a
  case-insensitive substring filter on the name.
- `GET /log` — the beacon log page: every sighting from the last 5 minutes,
  with a summary per asset and gateway (sightings, RSSI min/avg/max, smoothed
  RSSI, estimated distance) and the raw sightings, newest first.
- `GET /api/log[?minor=N][&format=csv]` — the same log as JSON, or as a CSV
  download, including gateway measurement time and radio-model parameters.
  Kept in memory only (`beaconlog.go`), so it's empty after a restart.
- `GET /api/gateways` — each gateway's sector and last heartbeat, west to
  east (spot a dead gateway).
- `GET /` — the UI: live search, asset cards, and the aerial map with each
  asset's estimated position and every gateway's sector outlined. Gateway
  markers dim when their heartbeat stops. Polls every 2 s.

## Zone resolution (tracker.go)

- **EMA smoothing** per (asset, gateway): `ema = 0.3·new + 0.7·old`. If a
  gateway's previous reading is older than the freshness window, the EMA
  restarts from the raw value instead of blending with stale signal.
- **Freshness**: only readings from the last 5 s compete for the sector.
- **Hysteresis**: a challenger gateway must beat the current sector's EMA by
  ≥ 4 dBm to take the asset — unless the current sector's reading has gone
  stale, in which case the loudest fresh gateway wins outright.
- **Staleness**: silent for 30 s → shown offline with its last sector and
  time; last-seen info is never deleted.
- **Proximity hint** from the winning EMA: ≥ −55 "very close", −55…−75
  "nearby", else "in the area".

Sectors are re-resolved on every sighting (~1 s per gateway), not on a timer,
so between sightings the last resolved sector stands until the 30 s staleness
cutoff.

## Layout

| File | Concern |
|---|---|
| `registry.go` | fleet UUID, gateway list (name, MAC, lat/lon), minor→name map |
| `geo.go` | map lat/lon box, lat/lon ↔ metres ↔ map conversions |
| `robust.go` | position filter: sea snap → outlier gate → median of 5 → One Euro |
| `landmask.go` | sea no-go zone: loads `geodata/landmask.png`, snaps points to nearest land |
| `tools/make_landmask.py` | regenerates the land mask (needs Pillow) |
| `simulation_test.go`, `tools/sim/` | filter simulation: `SIM_OUT=tools/sim/data.js go test -run TestSimulation .`, then open `tools/sim/index.html` |
| `parser.go` | wire format structs, iBeacon AD-structure parser |
| `beaconlog.go` | in-memory log of the last 5 minutes of sightings, for `/log` and `/api/log` |
| `tracker.go` | in-memory state, sector resolver, trilateration (mutex-guarded) |
| `server.go` | HTTP handlers, embedded templates/static |
| `main.go` | flags and wiring |
