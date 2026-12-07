package main

import (
	"math"
	"sort"
	"time"
)

// Robust position filter: the only position filter. Every raw position
// (rawPosition in tracker.go: trilateration, or a 1-2 gateway fallback) goes
// through these stages, and the result is the position shown on the map.
//
//  0. Sea no-go zone (landmask.go): a point in open water is snapped onto
//     the nearest shore or pier, or dropped if it's far out to sea. Assets
//     are on land, piers or pontoons, never in the water itself.
//  1. Outlier gate: drop points that are off the map, or further from the
//     current estimate than the asset could plausibly have moved. Raw
//     trilateration occasionally solves to a point tens or hundreds of
//     metres away; an EMA would still let each of those drag the dot.
//  2. Median of the last robustMedianN accepted points (x and y separately):
//     ignores the occasional bad point that slips through the gate, as long
//     as most recent points agree.
//  3. One Euro filter (Casiez et al., CHI 2012): an EMA whose smoothing
//     can adapt to speed: heavy smoothing while the asset sits still, quicker
//     response when it moves. The adaptive part is currently off (see
//     euroBeta) because simulated BLE noise swamps the speed estimate.
//
// All in map metres (geo.go). The tuning below is a starting point; refine it
// against real recordings once the gateways are at their real positions.
const (
	robustMedianN = 5 // points in the median window

	// Gate: a new point is accepted if it's within
	// gateSlackM + gateMaxSpeedMS*dt of the current estimate. The slack
	// covers trilateration's normal noise; the speed term covers real
	// movement (a trolley being walked is ~1.5 m/s).
	gateSlackM     = 25.0
	gateMaxSpeedMS = 3.0
	// gateResetN consecutive rejections means the asset has most likely
	// really moved (or the estimate was wrong to begin with), so the filter
	// restarts from the median of those rejected points instead of locking
	// itself out forever.
	gateResetN = 5
	// resetMinAnchors is how many gateways a rejected point must have come
	// from before it may count towards that restart. Only a trilaterated fix
	// qualifies: the 1- and 2-gateway fallbacks in rawPosition are positions
	// of convenience — a gateway's own location, or a point on the line
	// between two — so a run of them is not evidence that the asset moved
	// there, it is evidence that we have stopped being able to see it
	// properly. Without this, five 1-gateway fallbacks in a row teleport the
	// asset onto a gateway and the dot appears to wander between gateways.
	//
	// It cannot lock the filter out: the posFreshWindow check in update
	// re-bootstraps from the next point of any quality once nothing has been
	// accepted for that long.
	resetMinAnchors = 3
	// Points further than this outside the map edges are dropped outright.
	offMapMarginM = 30.0
	// A point in the water further than this from any land or pier is
	// dropped rather than snapped: it's noise, not a position near the
	// shore. Within it, the point is moved to the nearest land.
	seaSnapMaxM = 30.0

	// One Euro parameters. minCutoff (Hz) sets smoothing at rest: lower =
	// smoother but laggier. beta sets how fast smoothing relaxes with speed
	// (per m/s). dCutoff (Hz) smooths the speed estimate itself.
	//
	// Tuned on simulated data (TestRobustSimulatedNoiseAndMovement: ~8 m of
	// noise per point, 10% wild solutions, a 45 m walk at 1.5 m/s). At that
	// noise level the per-update speed estimate is dominated by jitter
	// (a stationary beacon "moves" at 5-20 m/s), so any beta > 0 mostly
	// un-smooths a beacon that is standing still; beta = 0 scored best.
	// Real moves are followed via the gate's reset instead. With beta = 0
	// this stage is a time-aware EMA (alpha ~0.045 at 4 updates/s). Try a
	// small beta (~0.005) again once real recordings show how noisy the
	// actual hardware is.
	euroMinCutoffHz = 0.03
	euroBeta        = 0.0
	euroDCutoffHz   = 0.1

	// Several gateways can report within the same instant; treat those as a
	// short step in time rather than dividing by zero.
	robustMinDt = 0.05 // seconds
)

type pointM struct{ x, y float64 }

type robustTriFilter struct {
	hist     []pointM // last accepted raw points, oldest first, <= robustMedianN
	rejected []pointM // consecutive rejected points since the last accept

	x, y    float64 // filtered output
	vx, vy  float64 // smoothed velocity, m/s
	updated time.Time
	ok      bool
}

// reset restarts the filter at p with history hist.
func (f *robustTriFilter) reset(p pointM, hist []pointM, now time.Time) {
	f.hist = hist
	f.rejected = nil
	f.x, f.y = p.x, p.y
	f.vx, f.vy = 0, 0
	f.updated = now
	f.ok = true
}

// update folds one raw point (map metres) into the filter. anchors is how
// many gateways produced it, as rawPosition reports: it does not affect
// whether the point is accepted, only whether a rejected one is allowed to
// pull the filter somewhere new (resetMinAnchors).
func (f *robustTriFilter) update(x, y float64, anchors int, now time.Time) {
	// Off the map: never a plausible position, and not evidence of a move.
	if x < -offMapMarginM || y < -offMapMarginM || x > mapWidthM+offMapMarginM || y > mapHeightM+offMapMarginM {
		return
	}

	// 0. Sea no-go zone.
	sx, sy, d, ok := mask.snapToLand(x, y)
	if !ok || d > seaSnapMaxM {
		return
	}
	x, y = sx, sy
	p := pointM{x, y}

	// First point, or the filter hasn't accepted anything for a while (the
	// asset may have moved anywhere): start over.
	if !f.ok || now.Sub(f.updated) > posFreshWindow {
		f.reset(p, []pointM{p}, now)
		return
	}

	dt := math.Max(now.Sub(f.updated).Seconds(), robustMinDt)

	// 1. Gate.
	if math.Hypot(x-f.x, y-f.y) > gateSlackM+gateMaxSpeedMS*dt {
		if anchors < resetMinAnchors {
			return // too weakly sourced to argue the asset has moved here
		}
		f.rejected = append(f.rejected, p)
		if len(f.rejected) >= gateResetN {
			f.reset(medianPoint(f.rejected), f.rejected, now)
		}
		return
	}
	f.rejected = nil

	// 2. Median.
	f.hist = append(f.hist, p)
	if len(f.hist) > robustMedianN {
		f.hist = f.hist[len(f.hist)-robustMedianN:]
	}
	m := medianPoint(f.hist)

	// 3. One Euro. Speed is estimated from the median's step relative to the
	// current output, smoothed, and its magnitude sets one cutoff shared by
	// both axes (movement is a 2D speed, not two independent ones).
	ad := euroAlpha(euroDCutoffHz, dt)
	f.vx = ad*(m.x-f.x)/dt + (1-ad)*f.vx
	f.vy = ad*(m.y-f.y)/dt + (1-ad)*f.vy
	a := euroAlpha(euroMinCutoffHz+euroBeta*math.Hypot(f.vx, f.vy), dt)
	f.x = a*m.x + (1-a)*f.x
	f.y = a*m.y + (1-a)*f.y
	f.updated = now
}

// euroAlpha is the One Euro filter's smoothing factor for a low-pass cutoff
// (Hz) at time step dt (s). It's a plain EMA weight, but computed per update
// from the time step.
func euroAlpha(cutoffHz, dt float64) float64 {
	tau := 1 / (2 * math.Pi * cutoffHz)
	return 1 / (1 + tau/dt)
}

// medianPoint is the per-axis median of pts (len >= 1). With an even count
// it averages the two middle values.
func medianPoint(pts []pointM) pointM {
	xs := make([]float64, len(pts))
	ys := make([]float64, len(pts))
	for i, p := range pts {
		xs[i], ys[i] = p.x, p.y
	}
	return pointM{median(xs), median(ys)}
}

func median(v []float64) float64 {
	sort.Float64s(v)
	n := len(v)
	if n%2 == 1 {
		return v[n/2]
	}
	return (v[n/2-1] + v[n/2]) / 2
}

// position is the filter's output, kept out of the water: the median and
// smoothing of points that are each on land can still fall between two
// piers, so the displayed position is snapped too. The internal state stays
// unsnapped so the smoothing itself isn't distorted.
func (f *robustTriFilter) position() (x, y float64) {
	x, y, _, _ = mask.snapToLand(f.x, f.y)
	return x, y
}
