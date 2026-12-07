package main

import (
	"math"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Zone resolution: loudest-gateway-wins over smoothed RSSI, with hysteresis.
const (
	emaAlpha    = 0.3              // ema = 0.3*new + 0.7*old
	freshWindow = 5 * time.Second  // readings older than this don't compete
	staleAfter  = 30 * time.Second // asset unheard for this long = offline
	hysteresis  = 4.0              // dBm a challenger must win by to take over
)

// Proximity hint thresholds on the winning EMA.
const (
	veryCloseRSSI = -55.0
	nearbyRSSI    = -75.0
)

// Position estimation: only a time-coherent, quality-checked trilateration is
// fed into the robust filter in robust.go. rawPosition retains the 1-2 gateway
// fallbacks solely for diagnostics and simulations; it is never a map pin.
const (
	// posFreshWindow is deliberately wider than freshWindow (zone
	// resolution's window). Gateways don't all report on the same second, so
	// at any instant freshWindow often catches only one or two gateways'
	// readings, too few to trilaterate. Widening the window here (but not
	// touching freshWindow, which still governs zone-flip hysteresis) lets a
	// beacon heard by 3 gateways over a staggered few seconds be solved.
	posFreshWindow = 15 * time.Second
	// maxAnchorSkew is the maximum time difference between samples used in a
	// single solve. A wide freshness window lets gateways report at different
	// moments, but a moving asset must not be triangulated from readings made
	// many seconds apart.
	maxAnchorSkew = 3 * time.Second

	// A range-only solution with poor geometry is numerically valid but not
	// useful. HDOP is dimensionless; lower is better. The residual is the RMS
	// disagreement between the solved ranges and the RSSI-derived ranges.
	maxPositionHDOP      = 6.0
	maxPositionResidualM = 20.0
	// Gateway timestamps are accepted only when their clock is plausibly close
	// to this server. Otherwise ObserveAt uses receipt time for safe fallback.
	maxGatewayClockDrift = 2 * time.Minute
)

const (
	txPowerRef   = -59.0 // Minew i3 factory RSSI at 1 m; overridden by the packet/config when available
	pathLossN    = 2.5   // default path-loss exponent; configure per gateway after surveying
	minDistanceM = 0.1   // floor on estimated distance
)

// rssiToDistance converts a smoothed RSSI reading to an estimated distance in
// metres via the log-distance path-loss model.
func rssiToDistance(rssiEMA float64) float64 {
	return rssiToDistanceModel(rssiEMA, txPowerRef, pathLossN)
}

// rssiToDistanceModel is the log-distance path-loss model with an explicit
// calibrated reference and exponent. RSSIAt1m is the beacon's advertised or
// surveyed RSSI at one metre; rssi is adjusted for any gateway offset before
// calling this function.
func rssiToDistanceModel(rssi, rssiAt1m, exponent float64) float64 {
	if exponent <= 0 {
		exponent = pathLossN
	}
	d := math.Pow(10, (rssiAt1m-rssi)/(10*exponent))
	return math.Max(d, minDistanceM)
}

// trilaterate solves the beacon's position from distances: each fresh
// gateway's RSSI-derived distance defines a circle around it, and
// (x,y) is the point that best fits every circle at once. Works in map metres
// (geo.go), the same unit rssiToDistance returns.
//
// With more than 2 anchors the system is overdetermined, so it's solved by
// least squares rather than exact circle intersection. Linearize by
// subtracting the reference gateway's circle equation from every other
// gateway's — the quadratic x²+y² term cancels, leaving one linear equation
// per non-reference gateway:
//
//	2(x_i-x_1)x + 2(y_i-y_1)y = (d_1²-d_i²) - (x_1²-x_i²) - (y_1²-y_i²)
//
// which stacks into A·[x,y]ᵀ=b, solved here via the 2x2 normal equations
// (AᵀA)[x,y]ᵀ=Aᵀb rather than pulling in a matrix library for a 2-unknown
// system.
//
// Needs at least 3 fresh, registered gateways: with exactly 2, linearizing
// collapses to a single line, not a point, and there's nothing principled to
// pick from it. ok is also false when the anchors are too close to collinear
// for the system to be well-conditioned (det ~= 0).
//
// The raw solution is noisy (RSSI swings several dBm even for a beacon that
// isn't moving) and occasionally lands far off; robust.go filters it.
func trilaterate(readings map[string]*reading, now time.Time) (x, y float64, ok bool) {
	pts := freshAnchors(readings, now)
	if len(pts) < 3 {
		return 0, 0, false
	}
	e, ok := solvePosition(pts)
	return e.x, e.y, ok
}

// anchor is one gateway that heard the beacon recently: its position and the
// RSSI-derived distance to the beacon, in map metres.
type anchor struct{ x, y, d float64 }

// positionEstimate carries the diagnostic quality of one nonlinear range
// solve. The estimate is only shown live when usable() is true.
type positionEstimate struct {
	x, y      float64
	residualM float64
	hdop      float64
}

func (e positionEstimate) usable() bool {
	return e.hdop <= maxPositionHDOP && e.residualM <= maxPositionResidualM
}

// freshAnchors returns registered gateways whose reports are both recent and
// mutually time-coherent. lastSeen is server receipt time (for liveness); the
// optional sampleAt is the gateway's reported measurement time. We start from
// the newest sample and exclude older reports beyond maxAnchorSkew so a moving
// beacon is never solved from a 15-second-wide time slice.
func freshAnchors(readings map[string]*reading, now time.Time) []anchor {
	type candidate struct {
		anchor
		sampleAt time.Time
	}
	var candidates []candidate
	latest := time.Time{}
	for gw, r := range readings {
		if now.Sub(r.lastSeen) > posFreshWindow {
			continue
		}
		z := gatewayZone[gw]
		if z == nil {
			continue // reading from a MAC not in the registry
		}
		sampleAt := r.sampleAt
		if sampleAt.IsZero() {
			sampleAt = r.lastSeen
		}
		if sampleAt.After(latest) {
			latest = sampleAt
		}
		candidates = append(candidates, candidate{
			anchor:   anchor{z.xM, z.yM, calibratedDistance(z, r)},
			sampleAt: sampleAt,
		})
	}
	pts := make([]anchor, 0, len(candidates))
	for _, c := range candidates {
		if latest.Sub(c.sampleAt) <= maxAnchorSkew {
			pts = append(pts, c.anchor)
		}
	}
	// A deterministic order prevents tiny map-iteration differences from
	// affecting the nonlinear iterations; unlike the old solver, no anchor is
	// privileged as a reference.
	sort.Slice(pts, func(i, j int) bool {
		if pts[i].x == pts[j].x {
			return pts[i].y < pts[j].y
		}
		return pts[i].x < pts[j].x
	})
	return pts
}

// solveAnchors preserves the small test-facing API while the estimator uses
// solvePosition's quality information.
func solveAnchors(pts []anchor) (x, y float64, ok bool) {
	e, ok := solvePosition(pts)
	return e.x, e.y, ok
}

// solvePosition minimizes actual circle residuals with weighted Gauss-Newton,
// rather than subtracting one arbitrarily chosen circle. RSSI noise is roughly
// proportional to range, hence the 1/d² weight. This avoids the old
// reference-anchor jump and reports residual/geometry so callers can reject a
// mathematically solvable but untrustworthy point.
func solvePosition(pts []anchor) (positionEstimate, bool) {
	if len(pts) < minPosGateways {
		return positionEstimate{}, false
	}

	var x, y float64
	for _, p := range pts {
		x += p.x
		y += p.y
	}
	x /= float64(len(pts))
	y /= float64(len(pts))

	for iter := 0; iter < 20; iter++ {
		var hxx, hxy, hyy, gx, gy float64
		for _, p := range pts {
			dx, dy := x-p.x, y-p.y
			rangeM := math.Hypot(dx, dy)
			if rangeM < minDistanceM {
				continue // derivative is undefined at an anchor; other anchors constrain it
			}
			ux, uy := dx/rangeM, dy/rangeM
			residual := rangeM - p.d
			w := 1 / math.Pow(math.Max(p.d, 1), 2)
			hxx += w * ux * ux
			hxy += w * ux * uy
			hyy += w * uy * uy
			gx += w * ux * residual
			gy += w * uy * residual
		}
		det := hxx*hyy - hxy*hxy
		if math.Abs(det) < 1e-12 {
			return positionEstimate{}, false
		}
		dx := (hyy*gx - hxy*gy) / det
		dy := (hxx*gy - hxy*gx) / det
		x -= dx
		y -= dy
		if math.Hypot(dx, dy) < 1e-4 {
			break
		}
	}

	var sumSq, hxx, hxy, hyy float64
	for _, p := range pts {
		dx, dy := x-p.x, y-p.y
		rangeM := math.Hypot(dx, dy)
		residual := rangeM - p.d
		sumSq += residual * residual
		if rangeM >= minDistanceM {
			ux, uy := dx/rangeM, dy/rangeM
			hxx += ux * ux
			hxy += ux * uy
			hyy += uy * uy
		}
	}
	det := hxx*hyy - hxy*hxy
	if det <= 1e-12 {
		return positionEstimate{}, false
	}
	trace := hxx + hyy
	disc := math.Sqrt(math.Max(trace*trace-4*det, 0))
	lambdaMin := (trace - disc) / 2
	if lambdaMin <= 1e-12 {
		return positionEstimate{}, false
	}
	hdop := math.Sqrt(trace / det)
	return positionEstimate{
		x:         x,
		y:         y,
		residualM: math.Sqrt(sumSq / float64(len(pts))),
		hdop:      hdop,
	}, true
}

// rawPosition is the unfiltered position, using as many gateways as have
// heard the beacon within posFreshWindow. Only n >= minPosGateways points are
// fed to the robust filter (updatePosition); the 1-2 gateway fallbacks below
// are still computed so callers can see what they would be. n is how many
// gateways the point came from:
//
//   - 3+: trilaterate.
//   - 2: the point between the two gateways that splits the line in the
//     ratio of their distances, so it sits nearer the louder one. Two
//     circles meet in two points (one either side of that line) and nothing
//     says which is right, so the line between them is the honest guess.
//     Also used when 3+ anchors are too close to collinear to trilaterate.
//   - 1: that gateway's own position.
//
// ok is false only when no registered gateway has heard the beacon recently.
func rawPosition(readings map[string]*reading, now time.Time) (x, y float64, n int, ok bool) {
	pts := freshAnchors(readings, now)
	if len(pts) == 0 {
		return 0, 0, 0, false
	}
	if len(pts) >= 3 {
		if x, y, ok := solveAnchors(pts); ok {
			return x, y, len(pts), true
		}
	}
	if len(pts) == 1 {
		return pts[0].x, pts[0].y, 1, true
	}
	a, b := pts[0], pts[1] // the two nearest
	t := 0.5
	if a.d+b.d > 0 {
		t = a.d / (a.d + b.d)
	}
	return a.x + t*(b.x-a.x), a.y + t*(b.y-a.y), 2, true
}

// reading is the smoothed signal for one (asset, gateway) pair.
type reading struct {
	ema        float64
	lastSeen   time.Time // server receipt time: used for liveness
	sampleAt   time.Time // gateway measurement time: used for synchronization
	txPowerRef float64   // advertised or surveyed beacon RSSI at one metre
}

type assetTrack struct {
	minor    uint16
	readings map[string]*reading // gateway MAC -> smoothed reading
	zoneGW   string              // gateway currently owning the asset
	lastSeen time.Time           // most recent sighting on any gateway

	// How many gateways the latest raw position came from (see rawPosition).
	posGateways int
	// When the robust filter last took a trilaterated (3+ gateway) point:
	// the time of the last live position.
	posAt time.Time
	// Quality of the latest accepted live position. These are exposed so a map
	// pin is never mistaken for a survey-grade coordinate.
	posResidualM float64
	posHDOP      float64

	// Gate + median + One Euro filtered trilateration; see robust.go.
	robust robustTriFilter
}

// minPosGateways is how many gateways must hear an asset (within
// posFreshWindow) for it to get a position at all. Below this the raw point
// is only a guess (on a gateway, or on the line between two), so it is
// neither fed to the robust filter nor drawn.
const minPosGateways = 3

// updatePosition feeds a fresh rawPosition() into the robust filter, but only
// a real trilateration (minPosGateways or more). It runs per sighting (not
// per API read), so the filtering doesn't depend on how often the UI polls.
func (a *assetTrack) updatePosition(now time.Time) {
	pts := freshAnchors(a.readings, now)
	a.posGateways = len(pts)
	if len(pts) < minPosGateways {
		return
	}
	e, ok := solvePosition(pts)
	if !ok || !e.usable() {
		return
	}
	if a.robust.update(e.x, e.y, now) {
		a.posAt = now
		a.posResidualM = e.residualM
		a.posHDOP = e.hdop
	}
}

// Tracker holds all in-memory state: per-asset signal readings and gateway
// heartbeats. Safe for concurrent use.
type Tracker struct {
	mu         sync.RWMutex
	tracks     map[uint16]*assetTrack
	heartbeats map[string]time.Time // gateway MAC -> last heartbeat
	log        beaconLog            // last logWindow of sightings; see beaconlog.go
	now        func() time.Time     // injectable clock for tests
}

func NewTracker() *Tracker {
	return &Tracker{
		tracks:     make(map[uint16]*assetTrack),
		heartbeats: make(map[string]time.Time),
		now:        time.Now,
	}
}

// Observe records a sighting received now. Production ingest calls ObserveAt
// so the solver can also use a verified gateway measurement timestamp.
func (t *Tracker) Observe(minor uint16, gatewayMAC string, rssi int) {
	t.ObserveAt(minor, gatewayMAC, rssi, txPowerRef, time.Time{})
}

// ObserveAt records one sighting. observedAt is trusted only when it is close
// to server time; a badly configured gateway clock falls back to receipt time
// instead of making every position look stale.
func (t *Tracker) ObserveAt(minor uint16, gatewayMAC string, rssi int, advertisedTxPower float64, observedAt time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if observedAt.IsZero() || math.Abs(now.Sub(observedAt).Seconds()) > maxGatewayClockDrift.Seconds() {
		observedAt = now
	}
	ref := calibratedTxPower(minor, advertisedTxPower)

	a := t.tracks[minor]
	if a == nil {
		a = &assetTrack{minor: minor, readings: make(map[string]*reading)}
		t.tracks[minor] = a
	}

	r := a.readings[gatewayMAC]
	if r == nil || now.Sub(r.lastSeen) > freshWindow {
		// First reading, or the old EMA is too stale to blend with — the
		// asset may have physically moved since. Start over from the raw
		// value rather than dragging in minutes-old signal.
		a.readings[gatewayMAC] = &reading{ema: float64(rssi), lastSeen: now, sampleAt: observedAt, txPowerRef: ref}
	} else {
		r.ema = emaAlpha*float64(rssi) + (1-emaAlpha)*r.ema
		r.lastSeen = now
		r.sampleAt = observedAt
		r.txPowerRef = ref
	}
	a.lastSeen = now

	a.resolveZone(now)
	a.updatePosition(now)
	t.logSighting(a, gatewayMAC, rssi, now)
}

// resolveZone picks the owning gateway. The current owner keeps the asset
// unless a fresh challenger beats it by >= hysteresis dBm; if the owner's
// reading has gone stale, the loudest fresh gateway takes over outright.
func (a *assetTrack) resolveZone(now time.Time) {
	cur := a.readings[a.zoneGW]
	curFresh := cur != nil && now.Sub(cur.lastSeen) <= freshWindow

	bestGW, bestEMA := "", math.Inf(-1)
	for gw, r := range a.readings {
		if gw == a.zoneGW || now.Sub(r.lastSeen) > freshWindow {
			continue
		}
		if r.ema > bestEMA {
			bestGW, bestEMA = gw, r.ema
		}
	}
	if bestGW == "" {
		return // no fresh challenger; keep current zone (staleness is handled at read time)
	}
	if !curFresh || bestEMA >= cur.ema+hysteresis {
		a.zoneGW = bestGW
	}
}

// Heartbeat records a gateway heartbeat.
func (t *Tracker) Heartbeat(gatewayMAC string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.heartbeats[gatewayMAC] = t.now()
}

// AssetView is the read-model served to the API and UI.
type AssetView struct {
	Name         string    `json:"name"`
	Minor        uint16    `json:"minor"`
	Zone         string    `json:"zone"`          // "" if never seen
	Proximity    string    `json:"proximity"`     // "" unless online
	RSSI         int       `json:"rssi"`          // winning EMA, rounded; 0 if never seen
	SecondsSince int       `json:"seconds_since"` // -1 if never seen
	LastSeen     time.Time `json:"last_seen"`     // zero if never seen
	Online       bool      `json:"online"`

	// RobGateways: how many gateways hear the asset right now (within
	// posFreshWindow).
	RobGateways int `json:"rob_gateways"`

	// RobLive: minPosGateways or more gateways hear the asset right now, so
	// RobX/RobY is its current position. False with HasRobust true: fewer
	// gateways hear it (or it's offline), and RobX/RobY is the previous
	// known position, from RobAt. Drawn faded in the UI.
	RobLive bool      `json:"rob_live"`
	RobAt   time.Time `json:"rob_at"` // time of the last live position; zero if none
	// Quality diagnostics for the latest accepted live position. HDOP describes
	// anchor geometry; residual is RSSI-circle disagreement; snap is the land
	// correction applied before display. Smaller values are better.
	RobResidualM float64 `json:"rob_residual_m"`
	RobHDOP      float64 `json:"rob_hdop"`
	RobSnapM     float64 `json:"rob_snap_m"`

	// RobX/RobY: trilateration through the robust filter in robust.go
	// (sea snap, outlier gate, median, One Euro), normalised 0..1 over the
	// map image; RobLat/RobLon the same as WGS84. Set (HasRobust) once the
	// asset has had a live position, and kept until the server restarts.
	RobX      float64 `json:"rob_x"`
	RobY      float64 `json:"rob_y"`
	RobLat    float64 `json:"rob_lat"`
	RobLon    float64 `json:"rob_lon"`
	HasRobust bool    `json:"has_robust"`
}

// Assets returns the current view of every registered asset (even ones never
// heard from) plus any fleet beacons seen with an unregistered minor.
func (t *Tracker) Assets() []AssetView {
	t.mu.RLock()
	defer t.mu.RUnlock()
	now := t.now()

	views := make(map[uint16]AssetView, len(assets)+len(t.tracks))
	for minor, name := range assets {
		views[minor] = AssetView{Name: name, Minor: minor, SecondsSince: -1}
	}
	for minor, a := range t.tracks {
		name := assetName(minor)
		if name == "" {
			name = "unregistered beacon " + itoa(minor)
		}
		age := now.Sub(a.lastSeen)
		v := AssetView{
			Name:         name,
			Minor:        minor,
			SecondsSince: int(age.Seconds()),
			LastSeen:     a.lastSeen,
			Online:       age <= staleAfter,
		}
		// Every track that Observe creates has a reading for its owning
		// gateway, and readings are never deleted — but this is a read path
		// serving live requests, and one future cleanup that drops a stale
		// reading would turn a missing entry into a nil dereference here.
		// Report what we have instead.
		if r := a.readings[a.zoneGW]; r != nil {
			v.Zone = zoneName(a.zoneGW)
			v.RSSI = int(math.Round(r.ema))
			if v.Online {
				v.Proximity = proximityHint(r.ema)
			}
		}
		// Live while minPosGateways or more gateways hear the asset right
		// now. With fewer (or offline), the last live position stays as
		// the previous known location, flagged not live.
		pts := freshAnchors(a.readings, now)
		n := len(pts)
		v.RobGateways = n
		if r := &a.robust; r.ok {
			x, y := r.position()
			v.RobX, v.RobY = metresToMap(x, y)
			v.RobLat, v.RobLon = metresToLatLon(x, y)
			v.RobAt = a.posAt
			v.RobResidualM = a.posResidualM
			v.RobHDOP = a.posHDOP
			v.RobSnapM = r.snapDistanceM()
			v.HasRobust = true
			if n >= minPosGateways && v.Online && now.Sub(a.posAt) <= maxAnchorSkew {
				e, solved := solvePosition(pts)
				v.RobLive = solved && e.usable()
			}
		}
		views[minor] = v
	}

	out := make([]AssetView, 0, len(views))
	for _, v := range views {
		out = append(out, v)
	}
	sortViews(out)
	return out
}

// Gateways returns each configured gateway's zone and last heartbeat.
type GatewayView struct {
	MAC              string    `json:"mac"`
	Zone             string    `json:"zone"`
	LastHeartbeat    time.Time `json:"last_heartbeat"` // zero if never
	SecondsSinceBeat int       `json:"seconds_since"`  // -1 if never
}

func (t *Tracker) Gateways() []GatewayView {
	t.mu.RLock()
	defer t.mu.RUnlock()
	now := t.now()

	// Declaration order is west to east, which is the useful order to read a
	// floor in — more useful than sorting by name.
	out := make([]GatewayView, 0, len(zones))
	for _, z := range zones {
		v := GatewayView{MAC: z.MAC, Zone: z.Name, SecondsSinceBeat: -1}
		if hb, ok := t.heartbeats[z.MAC]; ok {
			v.LastHeartbeat = hb
			v.SecondsSinceBeat = int(now.Sub(hb).Seconds())
		}
		out = append(out, v)
	}
	return out
}

func itoa(minor uint16) string {
	return strconv.Itoa(int(minor))
}

func sortViews(v []AssetView) {
	sort.Slice(v, func(i, j int) bool { return v[i].Name < v[j].Name })
}

func proximityHint(ema float64) string {
	switch {
	case ema >= veryCloseRSSI:
		return "very close"
	case ema >= nearbyRSSI:
		return "nearby"
	default:
		return "in the area"
	}
}
