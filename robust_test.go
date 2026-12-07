package main

import (
	"math"
	"math/rand"
	"testing"
	"time"
)

func TestMedianPoint(t *testing.T) {
	got := medianPoint([]pointM{{1, 50}, {100, 2}, {3, 3}, {2, 1}, {4, 4}})
	if got != (pointM{3, 3}) {
		t.Errorf("median = %v, want {3 3}", got)
	}
	if got := medianPoint([]pointM{{1, 1}, {3, 5}}); got != (pointM{2, 3}) {
		t.Errorf("even-count median = %v, want {2 3}", got)
	}
}

func TestRobustBootstrapsFromFirstPoint(t *testing.T) {
	var f robustTriFilter
	now := time.Now()
	f.update(100, 450, 3, now)
	if !f.ok || f.x != 100 || f.y != 450 {
		t.Errorf("after first point = (%v,%v,ok=%v), want (100,450,true)", f.x, f.y, f.ok)
	}
}

func TestRobustIgnoresSingleOutlier(t *testing.T) {
	var f robustTriFilter
	now := time.Now()
	for i := 0; i < 10; i++ {
		now = now.Add(250 * time.Millisecond)
		f.update(100, 450, 3, now)
	}
	now = now.Add(250 * time.Millisecond)
	f.update(60, 650, 3, now) // ~200 m away in a quarter second
	if d := math.Hypot(f.x-100, f.y-450); d > 0.01 {
		t.Errorf("estimate moved %.2f m on a single outlier, want it ignored", d)
	}
}

func TestRobustDropsOffMapPoints(t *testing.T) {
	var f robustTriFilter
	f.update(-500, -500, 3, time.Now())
	if f.ok {
		t.Error("filter bootstrapped from a point far off the map, want it dropped")
	}
}

func TestRobustFollowsRealMoveAfterRepeatedRejections(t *testing.T) {
	var f robustTriFilter
	now := time.Now()
	f.update(100, 450, 3, now)
	// The asset is now consistently somewhere else: every point is outside
	// the gate, so after gateResetN of them the filter must jump there.
	for i := 0; i < gateResetN; i++ {
		now = now.Add(10 * time.Millisecond)
		f.update(60, 650, 3, now)
	}
	if d := math.Hypot(f.x-60, f.y-650); d > 0.01 {
		t.Errorf("estimate is %.2f m from the new consistent position, want a reset onto it", d)
	}
}

// The flip side of the test above: a run of far-off points that came from
// fewer than resetMinAnchors gateways must not move the filter. Those are
// positions of convenience — a gateway's own location, or a point on the line
// between two — so a run of them means we have lost sight of the asset, not
// that it is now sitting on a gateway. This is what made the dot appear to
// wander between gateways in the 2026-12-07 recording.
func TestRobustIgnoresRepeatedWeaklySourcedPoints(t *testing.T) {
	var f robustTriFilter
	now := time.Now()
	f.update(100, 450, 3, now)

	// Twice gateResetN of them, all well outside the gate, all 1-gateway.
	for i := 0; i < 2*gateResetN; i++ {
		now = now.Add(10 * time.Millisecond)
		f.update(60, 650, 1, now)
	}
	if d := math.Hypot(f.x-100, f.y-450); d > 0.01 {
		t.Errorf("estimate moved %.2f m on 1-gateway fallbacks alone, want it to hold position", d)
	}

	// A 2-gateway run is equally inadmissible.
	for i := 0; i < 2*gateResetN; i++ {
		now = now.Add(10 * time.Millisecond)
		f.update(60, 650, 2, now)
	}
	if d := math.Hypot(f.x-100, f.y-450); d > 0.01 {
		t.Errorf("estimate moved %.2f m on 2-gateway fallbacks, want it to hold position", d)
	}

	// But it must not be locked out forever: once the same place is reported
	// by a real trilateration, the filter follows.
	for i := 0; i < gateResetN; i++ {
		now = now.Add(10 * time.Millisecond)
		f.update(60, 650, 3, now)
	}
	if d := math.Hypot(f.x-60, f.y-650); d > 0.01 {
		t.Errorf("estimate is %.2f m from the trilaterated position, want a reset onto it", d)
	}
}

// The staleness re-bootstrap is the escape hatch that keeps the guard above
// from stranding an asset: after posFreshWindow with nothing accepted, the
// next point restarts the filter whatever produced it.
func TestRobustStaleRestartAcceptsAWeaklySourcedPoint(t *testing.T) {
	var f robustTriFilter
	now := time.Now()
	f.update(100, 450, 3, now)
	f.update(150, 500, 1, now.Add(posFreshWindow+time.Second))
	if f.x != 150 || f.y != 500 {
		t.Errorf("filter at (%v,%v), want a fresh start at (150,500) even from one gateway", f.x, f.y)
	}
}

func TestRobustRestartsAfterStaleGap(t *testing.T) {
	var f robustTriFilter
	now := time.Now()
	f.update(100, 450, 3, now)
	f.update(150, 500, 3, now.Add(posFreshWindow+time.Second)) // within the gate's widened window anyway, but stale
	if f.x != 150 || f.y != 500 {
		t.Errorf("after a stale gap = (%v,%v), want a fresh start at (150,500)", f.x, f.y)
	}
}

// Simulated data: a stationary asset with metres of noise plus occasional
// wild trilateration jumps, then a walk, then rest again. Checks the two
// properties the filter exists for: steady when still, follows a real move.
func TestRobustSimulatedNoiseAndMovement(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	var f robustTriFilter
	now := time.Now()
	truth := pointM{60, 500} // city blocks on the west side: land all around
	step := func() {
		now = now.Add(250 * time.Millisecond) // ~4 Hz, four gateways at ~1 Hz each
		x, y := truth.x+rng.NormFloat64()*8, truth.y+rng.NormFloat64()*8
		if rng.Intn(10) == 0 { // 10% wild solutions
			x, y = truth.x+(rng.Float64()-0.5)*300, truth.y+(rng.Float64()-0.5)*300
		}
		f.update(x, y, 3, now)
	}
	errM := func() float64 { return math.Hypot(f.x-truth.x, f.y-truth.y) }

	// At rest for 60 s: after settling, the dot should stay close and calm.
	maxErr := 0.0
	for i := 0; i < 240; i++ {
		step()
		if i >= 120 {
			maxErr = math.Max(maxErr, errM())
		}
	}
	// (Plain EMA 0.1 on the same data: ~30 m worst case.)
	if maxErr > 8 {
		t.Errorf("stationary: max error after settling = %.1f m, want <= 8 m", maxErr)
	}

	// Walked 45 m east at 1.5 m/s, then left to rest for 20 s.
	for i := 0; i < 120; i++ {
		truth.x += 1.5 * 0.25
		step()
	}
	for i := 0; i < 80; i++ {
		step()
	}
	if e := errM(); e > 6 {
		t.Errorf("20 s after a 45 m move: error = %.1f m, want <= 6 m", e)
	}
}

func TestAssetsReportRobustPosition(t *testing.T) {
	tr, now := newTestTracker()
	// A well-conditioned triple; {gwA, gwB, gwC} is refused by solveAnchors.
	for _, gw := range []string{gwA, gwC, gwD} {
		*now = now.Add(100 * time.Millisecond)
		tr.Observe(1, gw, -65)
	}
	v := findAsset(t, tr, 1)
	if !v.HasRobust || v.RobGateways != 3 {
		t.Fatalf("has_robust=%v rob_gateways=%v, want a trilaterated position from 3 gateways", v.HasRobust, v.RobGateways)
	}
	if v.RobLat == 0 || v.RobLon == 0 {
		t.Errorf("robust lat/lon = (%v,%v), want them filled in", v.RobLat, v.RobLon)
	}
}

// landmask.go / sea no-go zone.

func TestLandMaskKnownPlaces(t *testing.T) {
	if mask.w != 528 || mask.h != 756 {
		t.Errorf("mask is %dx%d, want 528x756 (1 m cells over the map)", mask.w, mask.h)
	}
	// Every gateway is mounted on land.
	for _, z := range zones {
		if !mask.isLand(z.xM, z.yM) {
			t.Errorf("gateway %s is in the sea on the land mask", z.Name)
		}
	}
	// Open sea east of the breakwaters.
	if x, y := latLonToMetres(60.1545, 24.8960); mask.isLand(x, y) {
		t.Error("open sea east of the marina is marked as land")
	}
}

func TestLandMaskSnapsToNearestLand(t *testing.T) {
	x, y := latLonToMetres(60.1545, 24.8960) // open sea
	sx, sy, d, ok := mask.snapToLand(x, y)
	if !ok || !mask.isLand(sx, sy) {
		t.Fatalf("snap = (%v,%v,ok=%v), want a land point", sx, sy, ok)
	}
	if got := math.Hypot(sx-x, sy-y); !approxEqualTol(got, d, 1e-9) || d <= 0 {
		t.Errorf("reported distance %v, actual %v", d, got)
	}
	// Brute force: nothing on land is meaningfully closer than the snap.
	best := math.Inf(1)
	for i, land := range mask.land {
		if land {
			cx := (float64(i%mask.w) + 0.5) * mask.cellW
			cy := (float64(i/mask.w) + 0.5) * mask.cellH
			best = math.Min(best, math.Hypot(cx-x, cy-y))
		}
	}
	// The sweep in computeNearest is approximate: allow a cell or so, or a
	// few percent far out at sea (where points are dropped anyway).
	if d > best+math.Max(1.5, 0.03*best) {
		t.Errorf("snapped %.1f m, but land exists %.1f m away", d, best)
	}
}

func TestRobustSnapsSeaPointOntoLand(t *testing.T) {
	// Find a water cell a few metres from land, so it's within seaSnapMaxM.
	var wx, wy float64
	found := false
	for i := range mask.land {
		x := (float64(i%mask.w) + 0.5) * mask.cellW
		y := (float64(i/mask.w) + 0.5) * mask.cellH
		if _, _, d, _ := mask.snapToLand(x, y); d > 5 && d < 10 {
			wx, wy, found = x, y, true
			break
		}
	}
	if !found {
		t.Fatal("no water cell 5-10 m from land on the mask")
	}
	var f robustTriFilter
	f.update(wx, wy, 3, time.Now())
	if !f.ok || !mask.isLand(f.x, f.y) {
		t.Errorf("sea point (%.0f,%.0f) -> (%.0f,%.0f ok=%v), want it snapped onto land", wx, wy, f.x, f.y, f.ok)
	}
}

func TestRobustDropsPointFarOutAtSea(t *testing.T) {
	x, y := latLonToMetres(60.1545, 24.8960)
	if _, _, d, _ := mask.snapToLand(x, y); d <= seaSnapMaxM {
		t.Fatalf("test point only %.0f m from land, want > %v", d, seaSnapMaxM)
	}
	var f robustTriFilter
	f.update(x, y, 3, time.Now())
	if f.ok {
		t.Error("filter accepted a point far out at sea, want it dropped")
	}
}

func TestRobustDisplayedPositionNeverInSea(t *testing.T) {
	// Smoothing points that are each on land (say, on two neighbouring
	// piers) can put the internal estimate in the water between them; what's
	// shown must still be on land.
	var f robustTriFilter
	f.ok = true
	f.x, f.y = latLonToMetres(60.1545, 24.8960) // force internal state into the sea
	if x, y := f.position(); !mask.isLand(x, y) {
		t.Errorf("displayed position (%.0f,%.0f) is in the sea", x, y)
	}
}
