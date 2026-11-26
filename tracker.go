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
	emaAlpha    = 0.05             // ema = 0.3*new + 0.7*old
	freshWindow = 5 * time.Second  // readings older than this don't compete
	staleAfter  = 30 * time.Second // asset unheard for this long = offline
	hysteresis  = 4.0              // dBm a challenger must win by to take over
)

// Proximity hint thresholds on the winning EMA.
const (
	veryCloseRSSI = -55.0
	nearbyRSSI    = -75.0
)

// Position estimation: weighted-centroid over every gateway with a fresh
// reading, pulled toward whichever gateway hears the beacon loudest. Chosen
// over true trilateration because four sparse, noisy BLE anchors make a
// least-squares circle intersection unstable; a weighted average degrades
// gracefully instead of producing wild solutions.
const (
	// posFreshWindow is deliberately wider than freshWindow (zone
	// resolution's window). Gateways don't all report on the same second, so
	// at any instant freshWindow often catches only one gateway's reading —
	// estimatePosition/trilaterate then have exactly one anchor to work
	// with, and the estimate collapses onto that gateway's own position
	// outright rather than blending several. Widening the window here (but
	// not touching freshWindow, which still governs zone-flip hysteresis)
	// lets a beacon heard by 3 gateways over a staggered few seconds produce
	// a richer estimate instead of chasing whichever one is freshest.
	posFreshWindow = 15 * time.Second
)

const (
	txPowerRef   = -59.0 // Minew i3 factory RSSI at 1 m; recalibrate per beacon if needed
	pathLossN    = 2.5   // path-loss exponent; marina docks are partially obstructed
	minDistanceM = 0.1   // floor on estimated distance, so 1/d^2 can't blow up near d=0

	// Kalman filter tuning for the position estimate (see kalmanUpdate),
	// smoothing the raw weighted centroid on top of the per-gateway RSSI EMA
	// — the raw centroid can still jump between sightings, since one
	// gateway's RSSI ticking a couple of dBm shifts its weight relative to
	// the others. Both are in map metres (geo.go); tune alongside
	// txPowerRef/pathLossN once real hardware is calibrated.
	//
	// What matters for how jittery the dot looks isn't either constant on
	// its own but their ratio: fed one reading roughly every second (the
	// G1-E's cadence), the filter settles into a steady-state gain of
	// ~sqrt(posProcessVariancePerSec/posMeasurementVariance) once it's
	// tracked a beacon for a few seconds. Stationary BLE RSSI alone swings
	// several dBm, i.e. tens of percent in estimated distance, so a single
	// raw centroid reading deserves little trust — hence measurement
	// variance well above process variance, for a low (~0.16) steady-state
	// gain and heavy damping of noise on a beacon that hasn't actually moved.
	posProcessVariancePerSec = 3.0   // m²/s; assumed drift: ~1.7 m/s of "could have moved"
	posMeasurementVariance   = 100.0 // m²; assumed noise: ~10 m of distrust in one reading

	// triAlpha is the fixed-ratio EMA on the trilaterated position:
	// filtered = (1-triAlpha)*filtered + triAlpha*new. Trilateration swings
	// far harder on RSSI noise than the centroid, so it gets heavy smoothing.
	triAlpha = 0.1
)

// rssiToDistance converts a smoothed RSSI reading to an estimated distance in
// metres via the log-distance path-loss model.
func rssiToDistance(rssiEMA float64) float64 {
	d := math.Pow(10, (txPowerRef-rssiEMA)/(10*pathLossN))
	// if d < minDistanceM {
	// 	d = minDistanceM
	// }
	return d
}

// estimatePosition returns the RSSI-weighted centroid of every gateway with a
// fresh reading, in map metres (geo.go). ok is false when no fresh,
// registered gateway has heard the beacon.
func estimatePosition(readings map[string]*reading, now time.Time) (x, y float64, ok bool) {
	var sumW, sumWX, sumWY float64
	for gw, r := range readings {
		if now.Sub(r.lastSeen) > posFreshWindow {
			continue
		}
		z := gatewayZone[gw]
		if z == nil {
			continue // reading from a MAC not in the registry
		}
		d := rssiToDistance(r.ema)
		w := 1 / (d * d)
		sumW += w
		sumWX += w * z.xM
		sumWY += w * z.yM
	}
	if sumW == 0 {
		return 0, 0, false
	}
	return sumWX / sumW, sumWY / sumW, true
}

// trilaterate is the "true trilateration" alternative to estimatePosition:
// each fresh gateway's RSSI-derived distance defines a circle around it, and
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
// This exists for comparison against estimatePosition, not as the live map's
// position — see the package comment above estimatePosition for why the
// weighted centroid is the default: with only four sparse, noisy BLE
// anchors, trilateration is far more sensitive to RSSI noise and anchor
// geometry than the centroid, and can solve to a point well outside the
// marina entirely.
func trilaterate(readings map[string]*reading, now time.Time) (x, y float64, ok bool) {
	type anchor struct{ x, y, d float64 }
	var pts []anchor
	for gw, r := range readings {
		if now.Sub(r.lastSeen) > posFreshWindow {
			continue
		}
		z := gatewayZone[gw]
		if z == nil {
			continue // reading from a MAC not in the registry
		}
		pts = append(pts, anchor{z.xM, z.yM, rssiToDistance(r.ema)})
	}
	if len(pts) < 3 {
		return 0, 0, false
	}

	ref := pts[0]
	var sumAA, sumAB, sumBB, sumAC, sumBC float64
	for _, p := range pts[1:] {
		a := 2 * (p.x - ref.x)
		b := 2 * (p.y - ref.y)
		c := (ref.d*ref.d - p.d*p.d) - (ref.x*ref.x - p.x*p.x) - (ref.y*ref.y - p.y*p.y)
		sumAA += a * a
		sumAB += a * b
		sumBB += b * b
		sumAC += a * c
		sumBC += b * c
	}
	det := sumAA*sumBB - sumAB*sumAB
	if math.Abs(det) < 1e-9 {
		return 0, 0, false // anchors too close to collinear to solve
	}
	x = (sumAC*sumBB - sumBC*sumAB) / det
	y = (sumAA*sumBC - sumAB*sumAC) / det
	return x, y, true
}

// reading is the smoothed signal for one (asset, gateway) pair.
type reading struct {
	ema      float64
	lastSeen time.Time
}

type assetTrack struct {
	minor    uint16
	readings map[string]*reading // gateway MAC -> smoothed reading
	zoneGW   string              // gateway currently owning the asset
	lastSeen time.Time           // most recent sighting on any gateway

	// Kalman-filtered position estimate in map metres; see updatePosition. X
	// and Y are filtered independently (see kalmanUpdate for why that's fine
	// here).
	posX, posY       float64
	posVarX, posVarY float64
	posUpdated       time.Time
	hasPosition      bool

	// EMA-filtered trilateration estimate in map metres; see
	// updateTrilateration.
	triX, triY  float64
	triUpdated  time.Time
	hasTriPoint bool

	// Gate + median + One Euro filtered trilateration; see robust.go.
	robust robustTriFilter
}

// updateTrilateration folds a fresh trilaterate() solution into the running
// EMA: tri = 0.9*tri + 0.1*new. It runs per sighting (not per API read), so
// the smoothing doesn't depend on how often the UI polls. The first solution,
// or one after the filter has gone stale (no solution for posFreshWindow),
// bootstraps the filter outright rather than dragging in an old position.
func (a *assetTrack) updateTrilateration(now time.Time) {
	x, y, ok := trilaterate(a.readings, now)
	if !ok {
		return
	}
	a.robust.update(x, y, now)
	if !a.hasTriPoint || now.Sub(a.triUpdated) > posFreshWindow {
		a.triX, a.triY = x, y
	} else {
		a.triX = (1-triAlpha)*a.triX + triAlpha*x
		a.triY = (1-triAlpha)*a.triY + triAlpha*y
	}
	a.triUpdated = now
	a.hasTriPoint = true
}

// updatePosition folds a fresh raw weighted-centroid estimate into the
// running Kalman estimate, the same instinct as the per-gateway RSSI EMA one
// level down — a single noisy reading shifts one gateway's weight relative
// to the others, and without smoothing the dot would jitter between
// sightings even though the beacon hasn't moved — but principled about it:
// instead of a fixed blend ratio, each new measurement is weighted by how
// confident the filter currently is versus how much it trusts a single
// reading (kalmanUpdate's gain), so the estimate is *refined* over time
// rather than just averaged. The first-ever reading has nothing to blend
// with, so it bootstraps the filter outright.
func (a *assetTrack) updatePosition(now time.Time) {
	x, y, ok := estimatePosition(a.readings, now)
	if !ok {
		return // nothing fresh to estimate from; keep the last known position
	}
	if !a.hasPosition {
		a.posX, a.posVarX = x, posMeasurementVariance
		a.posY, a.posVarY = y, posMeasurementVariance
	} else {
		dt := now.Sub(a.posUpdated).Seconds()
		a.posX, a.posVarX = kalmanUpdate(a.posX, a.posVarX, x, dt)
		a.posY, a.posVarY = kalmanUpdate(a.posY, a.posVarY, y, dt)
	}
	a.posUpdated = now
	a.hasPosition = true
}

// kalmanUpdate folds one new measurement into an existing 1D estimate,
// treating the tracked quantity as a random walk (no assumed velocity, since
// marina assets mostly sit still or drift slowly between sightings):
//
//  1. Predict: grow the variance by how long it's been since the last
//     update — the longer the gap, the less the old estimate can be trusted,
//     since the beacon may genuinely have moved in the meantime.
//  2. Correct: blend the measurement in weighted by the Kalman gain — the
//     predicted variance relative to how noisy a single measurement is —
//     rather than a fixed ratio.
//
// A long gap inflates the predicted variance enough that the gain approaches
// 1, so a measurement after a long silence dominates outright — the same
// spirit as the old fixed-alpha version's explicit "reset after a stale
// gap" special case, except it now falls out of the model itself instead of
// needing a hardcoded threshold, and degrades smoothly instead of snapping.
//
// X and Y are run through this independently rather than as a proper 2D
// filter with a covariance matrix: gateway distance error is treated as
// roughly circular (not skewed toward one axis), so there's no cross-axis
// correlation to model, and decoupling keeps this a plain float, not a
// matrix library.
func kalmanUpdate(estimate, variance, measurement, dtSeconds float64) (newEstimate, newVariance float64) {
	predictedVariance := variance + posProcessVariancePerSec*dtSeconds
	gain := predictedVariance / (predictedVariance + posMeasurementVariance)
	newEstimate = estimate + gain*(measurement-estimate)
	newVariance = (1 - gain) * predictedVariance
	return newEstimate, newVariance
}

// Tracker holds all in-memory state: per-asset signal readings and gateway
// heartbeats. Safe for concurrent use.
type Tracker struct {
	mu         sync.RWMutex
	tracks     map[uint16]*assetTrack
	heartbeats map[string]time.Time // gateway MAC -> last heartbeat
	now        func() time.Time     // injectable clock for tests
}

func NewTracker() *Tracker {
	return &Tracker{
		tracks:     make(map[uint16]*assetTrack),
		heartbeats: make(map[string]time.Time),
		now:        time.Now,
	}
}

// Observe records one sighting of an asset by a gateway and re-resolves the
// asset's zone.
func (t *Tracker) Observe(minor uint16, gatewayMAC string, rssi int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()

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
		a.readings[gatewayMAC] = &reading{ema: float64(rssi), lastSeen: now}
	} else {
		r.ema = emaAlpha*float64(rssi) + (1-emaAlpha)*r.ema
		r.lastSeen = now
	}
	a.lastSeen = now

	a.resolveZone(now)
	a.updatePosition(now)
	a.updateTrilateration(now)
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
	X            float64   `json:"x"`            // Kalman-filtered weighted-centroid estimate, normalised 0..1 over the map image
	Y            float64   `json:"y"`            // meaningless unless HasPosition
	Lat          float64   `json:"lat"`          // the same estimate as WGS84 coordinates
	Lon          float64   `json:"lon"`          //
	HasPosition  bool      `json:"has_position"` // false until a fresh reading exists

	// TriX/TriY are the trilaterate() estimate, for comparison against the
	// weighted centroid above. Smoothed by a fixed EMA (triAlpha) rather than
	// the Kalman filter, and needs 3+ fresh gateways, so HasTrilateration is
	// false far more often than HasPosition.
	TriX             float64 `json:"tri_x"`
	TriY             float64 `json:"tri_y"`
	TriLat           float64 `json:"tri_lat"`
	TriLon           float64 `json:"tri_lon"`
	HasTrilateration bool    `json:"has_trilateration"`

	// RobX/RobY: the same trilateration through the robust filter in
	// robust.go (outlier gate, median, One Euro) instead of the plain EMA.
	// Shown under the same conditions as TriX/TriY.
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
		if a.hasPosition {
			v.X, v.Y = metresToMap(a.posX, a.posY)
			v.Lat, v.Lon = metresToLatLon(a.posX, a.posY)
			v.HasPosition = true
		}
		// Only report the filtered point while trilateration is still
		// solvable right now, as before filtering was added.
		if _, _, ok := trilaterate(a.readings, now); ok {
			if a.hasTriPoint {
				v.TriX, v.TriY = metresToMap(a.triX, a.triY)
				v.TriLat, v.TriLon = metresToLatLon(a.triX, a.triY)
				v.HasTrilateration = true
			}
			if r := &a.robust; r.ok {
				x, y := r.position()
				v.RobX, v.RobY = metresToMap(x, y)
				v.RobLat, v.RobLon = metresToLatLon(x, y)
				v.HasRobust = true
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
