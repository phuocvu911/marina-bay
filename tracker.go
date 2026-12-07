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
	// zoneEMAAlpha smooths the RSSI that zone resolution compares, and has to
	// stay responsive: a challenger has the hysteresis margin below to clear,
	// and an asset is called offline after staleAfter, so an EMA that crawls
	// leaves a zone that never flips before the asset falls silent.
	//
	// Position estimation wants the exact opposite and has its own, far
	// heavier posEMAAlpha. One alpha cannot serve both.
	zoneEMAAlpha = 0.3              // ema = 0.3*new + 0.7*old
	freshWindow  = 5 * time.Second  // readings older than this don't compete
	staleAfter   = 30 * time.Second // asset unheard for this long = offline
	hysteresis   = 4.0              // dBm a challenger must win by to take over
)

// Proximity hint thresholds on the winning EMA.
const (
	veryCloseRSSI = -55.0
	nearbyRSSI    = -75.0
)

// Position estimation: rawPosition (trilateration, or a fallback with fewer
// than 3 gateways) fed into the robust filter in robust.go.
const (
	// posFreshWindow is deliberately wider than freshWindow (zone
	// resolution's window). Gateways don't all report on the same second, so
	// at any instant freshWindow often catches only one or two gateways'
	// readings, too few to trilaterate. Widening the window here (but not
	// touching freshWindow, which still governs zone-flip hysteresis) lets a
	// beacon heard by 3 gateways over a staggered few seconds be solved.
	posFreshWindow = 15 * time.Second
)

const (
	txPowerRef   = -59.0 // Minew i3 factory RSSI at 1 m; recalibrate per beacon if needed
	pathLossN    = 2.5   // path-loss exponent; marina docks are partially obstructed
	minDistanceM = 0.1   // floor on estimated distance (currently unused, see rssiToDistance)

	// posEMAAlpha smooths the RSSI that feeds rssiToDistance, and is
	// deliberately much heavier than zoneEMAAlpha. The path-loss model turns
	// every dB of noise into metres of error, and the robust filter
	// downstream can only reject a bad point — it cannot recover a distance
	// that was wrong on the way in. A zone decision only needs to know which
	// gateway is loudest; a distance needs to know how loud, which takes far
	// more samples to settle.
	posEMAAlpha = 0.05

	// minAnchorRSSI is the weakest smoothed reading allowed to contribute a
	// distance. Below it the path-loss model is reading mostly noise: in the
	// 2026-12-07 marina recording the one gateway that only ever heard the
	// trolley at -79..-81 dBm contributed 32 of 418 readings and dragged the
	// fix into the worst constellation available (see maxAnchorCond).
	//
	// This governs position only. Zone resolution compares zoneEMA and is
	// untouched: a faint gateway is still perfectly good evidence of which
	// end of the marina an asset is at, which is all a zone claims.
	minAnchorRSSI = -78.0

	// maxAnchorCond caps how ill-conditioned an anchor constellation may be
	// before its solution is refused. It is the condition number of A in
	// A·[x,y]ᵀ=b, so it measures directly how much the solve amplifies error
	// in the distances.
	//
	// Scale matters here. The old guard, |det| < 1e-9, could never fire: det
	// grows with the fourth power of the gateway separations, so for this
	// marina's gateways (24-65 m apart) even the worst triple scores 3.4e5,
	// fourteen orders of magnitude above that threshold. Measured on the real
	// registry, the three usable constellations condition at 2.3-3.0 while
	// {aallonmurtaja, clubhouse etela, kalastus} — whose anchors enclose
	// 73 m² against the others' 551-1262 m² — conditions at 29 and solved to
	// a point 119 m away from where every other constellation put the same
	// asset. 10 sits in the empty space between those two groups.
	maxAnchorCond = 10.0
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
	pts := strongAnchors(freshAnchors(readings, now))
	if len(pts) < 3 {
		return 0, 0, false
	}
	return solveAnchors(pts)
}

// anchor is one gateway that heard the beacon recently: its position, the
// RSSI-derived distance to the beacon (both in map metres) and the smoothed
// reading that distance came from.
type anchor struct{ x, y, d, rssi float64 }

// freshAnchors returns every registered gateway with a reading inside
// posFreshWindow, nearest (loudest) first.
func freshAnchors(readings map[string]*reading, now time.Time) []anchor {
	var pts []anchor
	for gw, r := range readings {
		if now.Sub(r.lastSeen) > posFreshWindow {
			continue
		}
		z := gatewayZone[gw]
		if z == nil {
			continue // reading from a MAC not in the registry
		}
		pts = append(pts, anchor{z.xM, z.yM, rssiToDistance(r.posEMA), r.posEMA})
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].d < pts[j].d })
	return pts
}

// strongAnchors drops the anchors whose reading is too weak to carry a
// distance (minAnchorRSSI). pts must be sorted as freshAnchors returns it:
// rssiToDistance is strictly decreasing in RSSI, so nearest-first is also
// loudest-first and the anchors that survive are a prefix.
func strongAnchors(pts []anchor) []anchor {
	for i, p := range pts {
		if p.rssi < minAnchorRSSI {
			return pts[:i]
		}
	}
	return pts
}

// solveAnchors is trilaterate's solve over 3+ anchors: the linear
// least-squares solution (solveAnchorsLinear) as a starting point, refined by
// weighting each gateway by how much its distance can be trusted
// (refineWeighted).
func solveAnchors(pts []anchor) (x, y float64, ok bool) {
	x, y, ok = solveAnchorsLinear(pts)
	if !ok {
		return 0, 0, false
	}
	if wx, wy, ok := refineWeighted(pts, x, y); ok {
		return wx, wy, true
	}
	return x, y, true // refinement didn't settle; keep the linear solution
}

// Weighted refinement tuning. RSSI noise is a roughly constant error in dB,
// which the log-distance model turns into a distance error proportional to
// the distance: a gateway twice as far is about twice as uncertain, so it
// gets a quarter of the weight (1/d^2). weightMinDistM floors d so a very
// close gateway can't take all the weight.
const (
	weightMinDistM  = 2.0
	refineMaxIter   = 20
	refineTolM      = 0.01 // stop once a step moves the point less than this
	refineMaxShiftM = 200  // a refinement this far from the start has diverged
)

// refineWeighted improves a position estimate by weighted least squares on
// the actual circle equations: it finds the point whose distances to the
// gateways best match their RSSI distances, with each gateway's mismatch
// weighted by 1/d^2. Solved by Gauss-Newton from (x0,y0). ok is false if it
// doesn't converge, so the caller can keep (x0,y0).
func refineWeighted(pts []anchor, x0, y0 float64) (x, y float64, ok bool) {
	x, y = x0, y0
	for range refineMaxIter {
		var jtwj11, jtwj12, jtwj22, jtwe1, jtwe2 float64
		for _, p := range pts {
			dx, dy := x-p.x, y-p.y
			r := math.Hypot(dx, dy)
			if r < 1e-6 {
				r = 1e-6 // sitting on a gateway: direction undefined, any will do
			}
			ux, uy := dx/r, dy/r // d(r)/d(x,y)
			e := r - p.d         // mismatch, metres
			d := math.Max(p.d, weightMinDistM)
			w := 1 / (d * d)
			jtwj11 += w * ux * ux
			jtwj12 += w * ux * uy
			jtwj22 += w * uy * uy
			jtwe1 += w * ux * e
			jtwe2 += w * uy * e
		}
		det := jtwj11*jtwj22 - jtwj12*jtwj12
		if math.Abs(det) < 1e-12 {
			return 0, 0, false
		}
		sx := -(jtwj22*jtwe1 - jtwj12*jtwe2) / det
		sy := -(jtwj11*jtwe2 - jtwj12*jtwe1) / det
		x, y = x+sx, y+sy
		if math.IsNaN(x) || math.IsNaN(y) || math.Hypot(x-x0, y-y0) > refineMaxShiftM {
			return 0, 0, false
		}
		if math.Hypot(sx, sy) < refineTolM {
			return x, y, true
		}
	}
	return 0, 0, false
}

// solveAnchorsLinear is the unweighted linear least-squares solve over 3+
// anchors: subtracting the nearest gateway's circle equation from each
// other's cancels the squared terms and leaves a linear system.
func solveAnchorsLinear(pts []anchor) (x, y float64, ok bool) {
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
	if det <= 0 {
		return 0, 0, false // singular: the anchors are exactly collinear
	}

	// AᵀA is 2x2 and symmetric positive definite here, so its eigenvalues
	// come straight out of the trace and determinant, and cond(A) is the
	// square root of their ratio. Note this depends only on where the
	// gateways are, not on the distances: conditioning is a property of the
	// constellation, so a bad one is bad for every reading it ever produces —
	// and refusing it here also spares refineWeighted, whose Gauss-Newton
	// step is built on the same geometry and so inherits the same weakness.
	tr := sumAA + sumBB
	disc := tr*tr/4 - det
	if disc < 0 {
		disc = 0 // symmetric PD: only float error can put this below zero
	}
	root := math.Sqrt(disc)
	lMax, lMin := tr/2+root, tr/2-root
	if lMin <= 0 || math.Sqrt(lMax/lMin) > maxAnchorCond {
		return 0, 0, false
	}

	x = (sumAC*sumBB - sumBC*sumAB) / det
	y = (sumAA*sumBC - sumAB*sumAC) / det
	return x, y, true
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
//     Also used when 3+ anchors are too ill-conditioned to trilaterate.
//   - 1: that gateway's own position.
//
// The minAnchorRSSI floor applies to the first two cases, which use an
// estimated distance, and not to the third, which uses only the gateway's
// identity: "somewhere near this gateway" survives a faint reading intact,
// so a barely-heard asset still appears on the map rather than vanishing.
//
// ok is false only when no registered gateway has heard the beacon recently.
func rawPosition(readings map[string]*reading, now time.Time) (x, y float64, n int, ok bool) {
	fresh := freshAnchors(readings, now)
	if len(fresh) == 0 {
		return 0, 0, 0, false
	}
	pts := strongAnchors(fresh)
	if len(pts) >= 3 {
		if x, y, ok := solveAnchors(pts); ok {
			return x, y, len(pts), true
		}
	}
	if len(pts) >= 2 {
		a, b := pts[0], pts[1] // the two nearest
		t := 0.5
		if a.d+b.d > 0 {
			t = a.d / (a.d + b.d)
		}
		return a.x + t*(b.x-a.x), a.y + t*(b.y-a.y), 2, true
	}
	return fresh[0].x, fresh[0].y, 1, true
}

// reading is the smoothed signal for one (asset, gateway) pair: two EMAs over
// the same raw RSSI, because the two consumers want opposite things from it.
// See zoneEMAAlpha and posEMAAlpha.
type reading struct {
	zoneEMA  float64 // responsive; drives zone resolution and the API's rssi
	posEMA   float64 // heavily smoothed; drives rssiToDistance
	lastSeen time.Time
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
	x, y, n, ok := rawPosition(a.readings, now)
	if !ok {
		n = 0
	}
	a.posGateways = n
	if n < minPosGateways {
		return
	}
	a.robust.update(x, y, now)
	if a.robust.ok {
		a.posAt = now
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
		a.readings[gatewayMAC] = &reading{zoneEMA: float64(rssi), posEMA: float64(rssi), lastSeen: now}
	} else {
		r.zoneEMA = zoneEMAAlpha*float64(rssi) + (1-zoneEMAAlpha)*r.zoneEMA
		r.posEMA = posEMAAlpha*float64(rssi) + (1-posEMAAlpha)*r.posEMA
		r.lastSeen = now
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
		if r.zoneEMA > bestEMA {
			bestGW, bestEMA = gw, r.zoneEMA
		}
	}
	if bestGW == "" {
		return // no fresh challenger; keep current zone (staleness is handled at read time)
	}
	if !curFresh || bestEMA >= cur.zoneEMA+hysteresis {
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
			v.RSSI = int(math.Round(r.zoneEMA))
			if v.Online {
				v.Proximity = proximityHint(r.zoneEMA)
			}
		}
		// Live while minPosGateways or more gateways hear the asset right
		// now. With fewer (or offline), the last live position stays as
		// the previous known location, flagged not live.
		n := len(freshAnchors(a.readings, now))
		v.RobGateways = n
		if r := &a.robust; r.ok {
			x, y := r.position()
			v.RobX, v.RobY = metresToMap(x, y)
			v.RobLat, v.RobLon = metresToLatLon(x, y)
			v.RobAt = a.posAt
			v.HasRobust = true
			if n >= minPosGateways && v.Online {
				_, _, v.RobLive = trilaterate(a.readings, now)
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
