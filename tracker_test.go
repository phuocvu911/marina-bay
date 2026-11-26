package main

import (
	"math"
	"testing"
	"time"
)

const (
	gwA = "ac233fc26fb0" // zoomedgrid2
	gwB = "ac233fc270d4" // raceoffice
	gwC = "ac233fc26fad" // zoomedgrid3
)

// distanceToRSSI is rssiToDistance's inverse, so tests can build a reading
// that pins down an exact known distance instead of reasoning backward from
// an arbitrary RSSI number.
func distanceToRSSI(d float64) float64 {
	return txPowerRef - 10*pathLossN*math.Log10(d)
}

// gwM returns a registered gateway's position in map metres.
func gwM(mac string) (x, y float64) {
	z := gatewayZone[mac]
	return z.xM, z.yM
}

// approxEqualTol compares within an explicit tolerance.
func approxEqualTol(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

// newTestTracker returns a tracker with a controllable clock.
func newTestTracker() (*Tracker, *time.Time) {
	tr := NewTracker()
	now := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
	tr.now = func() time.Time { return now }
	return tr, &now
}

func findAsset(t *testing.T, tr *Tracker, minor uint16) AssetView {
	t.Helper()
	for _, v := range tr.Assets() {
		if v.Minor == minor {
			return v
		}
	}
	t.Fatalf("asset minor=%d not in Assets()", minor)
	return AssetView{}
}

func TestEMASmoothing(t *testing.T) {
	tr, _ := newTestTracker()
	tr.Observe(1, gwA, -60)
	tr.Observe(1, gwA, -50)
	// ema = 0.3*(-50) + 0.7*(-60) = -57
	if got := findAsset(t, tr, 1).RSSI; got != -57 {
		t.Errorf("smoothed RSSI = %d, want -57", got)
	}
}

func TestEMAResetsAfterStaleGap(t *testing.T) {
	tr, now := newTestTracker()
	tr.Observe(1, gwA, -60)
	*now = now.Add(6 * time.Second) // beyond the 5s freshness window
	tr.Observe(1, gwA, -40)
	// Old EMA is too stale to blend with; start over from the raw value.
	if got := findAsset(t, tr, 1).RSSI; got != -40 {
		t.Errorf("RSSI after stale gap = %d, want -40 (reset, not blended)", got)
	}
}

func TestHysteresisNoFlipUnderMargin(t *testing.T) {
	tr, _ := newTestTracker()
	tr.Observe(1, gwA, -60)
	tr.Observe(1, gwB, -57) // only 3 dBm louder — must not steal the asset
	if got := findAsset(t, tr, 1).Zone; got != "zoomedgrid2" {
		t.Errorf("zone = %q, want zoomedgrid2 (3 dBm is under the 4 dBm margin)", got)
	}
}

func TestHysteresisFlipsAtMargin(t *testing.T) {
	tr, _ := newTestTracker()
	tr.Observe(1, gwA, -60)
	tr.Observe(1, gwB, -56) // exactly 4 dBm louder — takes over
	if got := findAsset(t, tr, 1).Zone; got != "raceoffice" {
		t.Errorf("zone = %q, want raceoffice (4 dBm meets the margin)", got)
	}
}

func TestHysteresisFlipsAsChallengerEMAClimbs(t *testing.T) {
	tr, _ := newTestTracker()
	tr.Observe(1, gwA, -60)
	tr.Observe(1, gwB, -57) // ema -57: under margin, stays
	if got := findAsset(t, tr, 1).Zone; got != "zoomedgrid2" {
		t.Fatalf("zone = %q, want zoomedgrid2 before margin met", got)
	}
	tr.Observe(1, gwB, -50) // ema = 0.3*(-50)+0.7*(-57) = -54.9: beats -56
	if got := findAsset(t, tr, 1).Zone; got != "raceoffice" {
		t.Errorf("zone = %q, want raceoffice once EMA clears the margin", got)
	}
}

func TestStaleCurrentZoneSwitchesWithoutMargin(t *testing.T) {
	tr, now := newTestTracker()
	tr.Observe(1, gwA, -60)
	*now = now.Add(6 * time.Second) // gwA's reading falls out of the freshness window
	tr.Observe(1, gwB, -80)         // much quieter, but the only fresh gateway
	if got := findAsset(t, tr, 1).Zone; got != "raceoffice" {
		t.Errorf("zone = %q, want raceoffice (stale owner loses without margin)", got)
	}
}

func TestStalenessTransition(t *testing.T) {
	tr, now := newTestTracker()
	tr.Observe(1, gwA, -60)

	*now = now.Add(29 * time.Second)
	if v := findAsset(t, tr, 1); !v.Online {
		t.Error("asset should still be online at 29s")
	}

	*now = now.Add(2 * time.Second) // 31s total
	v := findAsset(t, tr, 1)
	if v.Online {
		t.Error("asset should be offline after 30s of silence")
	}
	if v.Zone != "zoomedgrid2" {
		t.Errorf("last-seen zone = %q, want zoomedgrid2 (never delete last-seen info)", v.Zone)
	}
	if v.SecondsSince != 31 {
		t.Errorf("seconds_since = %d, want 31", v.SecondsSince)
	}
}

func TestNeverSeenAssetListedOffline(t *testing.T) {
	tr, _ := newTestTracker()
	v := findAsset(t, tr, 2) // trolley, registered but never heard
	if v.Name != "trolley" || v.Online || v.SecondsSince != -1 || v.Zone != "" {
		t.Errorf("never-seen asset view = %+v, want offline trolley with no zone", v)
	}
}

// Assets() is a live request path. A track whose owning gateway has no reading
// is unreachable through Observe today, but it must degrade to "no signal
// data" rather than panicking if that ever changes.
func TestAssetsSurvivesOwningGatewayWithNoReading(t *testing.T) {
	tr, _ := newTestTracker()
	tr.tracks[7] = &assetTrack{
		minor:    7,
		readings: map[string]*reading{},
		zoneGW:   gwA,
		lastSeen: tr.now(),
	}

	v := findAsset(t, tr, 7) // must not panic
	if v.RSSI != 0 || v.Proximity != "" || v.Zone != "" {
		t.Errorf("view = %+v, want no zone or signal data when the owner has no reading", v)
	}
}

func approxEqual(a, b float64) bool {
	const epsilon = 1e-9
	d := a - b
	return d > -epsilon && d < epsilon
}

// estimatePosition is the raw, single-shot calculation (no rolling average),
// so these exercise it directly rather than through Tracker.Observe.

func TestEstimatePositionWeightedCentroidAtEqualSignal(t *testing.T) {
	now := time.Now()
	readings := map[string]*reading{
		gwA: {ema: -60, lastSeen: now},
		gwB: {ema: -60, lastSeen: now},
	}
	// Equal RSSI -> equal weight -> the plain midpoint of the two gateways.
	x, y, ok := estimatePosition(readings, now)
	if !ok {
		t.Fatal("ok = false, want true")
	}
	ax, ay := gwM(gwA)
	bx, by := gwM(gwB)
	if wantX := (ax + bx) / 2; !approxEqual(x, wantX) {
		t.Errorf("X = %v, want %v", x, wantX)
	}
	if wantY := (ay + by) / 2; !approxEqual(y, wantY) {
		t.Errorf("Y = %v, want %v", y, wantY)
	}
}

func TestEstimatePositionPullsTowardLouderGateway(t *testing.T) {
	now := time.Now()
	readings := map[string]*reading{
		gwA: {ema: -40, lastSeen: now}, // much louder = much closer
		gwB: {ema: -90, lastSeen: now},
	}
	x, y, ok := estimatePosition(readings, now)
	if !ok {
		t.Fatal("ok = false, want true")
	}
	// Nowhere near the midpoint: the estimate should sit much closer to gwA's
	// own position than to gwB's.
	ax, ay := gwM(gwA)
	bx, by := gwM(gwB)
	distToA := math.Hypot(x-ax, y-ay)
	distToB := math.Hypot(x-bx, y-by)
	if distToA >= distToB {
		t.Errorf("estimate (%.4f,%.4f) is not closer to the louder gateway (dist %.4f vs %.4f)", x, y, distToA, distToB)
	}
}

func TestEstimatePositionIgnoresStaleReadings(t *testing.T) {
	now := time.Now()
	readings := map[string]*reading{
		gwA: {ema: -60, lastSeen: now.Add(-16 * time.Second)}, // outside posFreshWindow
		gwB: {ema: -80, lastSeen: now},
	}
	x, y, ok := estimatePosition(readings, now)
	if !ok {
		t.Fatal("ok = false, want true")
	}
	// Only gwB is fresh, so the estimate must sit exactly on gwB.
	if bx, by := gwM(gwB); !approxEqual(x, bx) || !approxEqual(y, by) {
		t.Errorf("position = (%v,%v), want gwB's own position (%v,%v)", x, y, bx, by)
	}
}

func TestEstimatePositionUnknownGatewayIgnored(t *testing.T) {
	now := time.Now()
	readings := map[string]*reading{"deadbeef0000": {ema: -50, lastSeen: now}}
	if _, _, ok := estimatePosition(readings, now); ok {
		t.Error("ok = true with only an unregistered gateway, want false")
	}
}

func TestEstimatePositionNoReadingsHasNoPosition(t *testing.T) {
	tr, _ := newTestTracker()
	if v := findAsset(t, tr, 2); v.HasPosition { // trolley, never observed
		t.Errorf("HasPosition = true for a never-seen asset, want false")
	}
}

func TestRSSIToDistanceLouderIsCloser(t *testing.T) {
	if d1, d2 := rssiToDistance(-40), rssiToDistance(-80); d1 >= d2 {
		t.Errorf("rssiToDistance(-40) = %v, rssiToDistance(-80) = %v, want the louder reading closer", d1, d2)
	}
}

// trilaterate is the alternative "true trilateration" estimator; these
// exercise it directly, the same way as the estimatePosition tests above.

func TestTrilaterateRecoversKnownPoint(t *testing.T) {
	now := time.Now()
	// A point with an exact, hand-computed distance to three real gateways,
	// so trilaterate has to solve back to it exactly, not just approximately.
	// Placed 20 m east and 15 m south of gwA, so it's metres away from every
	// gateway wherever the registry puts them.
	ax, ay := gwM(gwA)
	wantX, wantY := ax+20, ay+15
	dist := func(mac string) float64 {
		gx, gy := gwM(mac)
		return math.Hypot(wantX-gx, wantY-gy)
	}
	readings := map[string]*reading{
		gwA: {ema: distanceToRSSI(dist(gwA)), lastSeen: now},
		gwC: {ema: distanceToRSSI(dist(gwC)), lastSeen: now},
		gwB: {ema: distanceToRSSI(dist(gwB)), lastSeen: now},
	}
	x, y, ok := trilaterate(readings, now)
	if !ok {
		t.Fatal("ok = false, want true")
	}
	const epsilon = 1e-6
	if math.Abs(x-wantX) > epsilon || math.Abs(y-wantY) > epsilon {
		t.Errorf("trilaterate = (%v,%v), want (%v,%v)", x, y, wantX, wantY)
	}
}

func TestTrilaterateNeedsAtLeastThreeAnchors(t *testing.T) {
	now := time.Now()
	readings := map[string]*reading{
		gwA: {ema: -60, lastSeen: now},
		gwB: {ema: -60, lastSeen: now},
	}
	if _, _, ok := trilaterate(readings, now); ok {
		t.Error("ok = true with only 2 fresh anchors, want false (linearized system is a line, not a point)")
	}
}

func TestTrilaterateIgnoresStaleReadings(t *testing.T) {
	now := time.Now()
	readings := map[string]*reading{
		gwA: {ema: -60, lastSeen: now.Add(-16 * time.Second)}, // outside posFreshWindow
		gwB: {ema: -60, lastSeen: now},
		gwC: {ema: -60, lastSeen: now},
	}
	// Only 2 of the 3 readings are fresh, so this is really the 2-anchor case.
	if _, _, ok := trilaterate(readings, now); ok {
		t.Error("ok = true with only 2 fresh anchors (one stale), want false")
	}
}

func TestTrilaterateCollinearAnchorsFail(t *testing.T) {
	now := time.Now()
	// Inject three collinear fake gateways directly into gatewayZone, the
	// package-level MAC->Zone index — the real registry's gateways aren't
	// collinear, so this is the only way to exercise the singular case.
	fake := map[string]*Zone{
		"faketri1": {Name: "faketri1", xM: 50, yM: 200},
		"faketri2": {Name: "faketri2", xM: 250, yM: 200},
		"faketri3": {Name: "faketri3", xM: 450, yM: 200},
	}
	for mac, z := range fake {
		gatewayZone[mac] = z
	}
	t.Cleanup(func() {
		for mac := range fake {
			delete(gatewayZone, mac)
		}
	})

	readings := map[string]*reading{
		"faketri1": {ema: -50, lastSeen: now},
		"faketri2": {ema: -55, lastSeen: now},
		"faketri3": {ema: -60, lastSeen: now},
	}
	if _, _, ok := trilaterate(readings, now); ok {
		t.Error("ok = true with collinear anchors, want false (system is singular)")
	}
}

// kalmanUpdate is the core smoothing math; these exercise it directly, the
// same way as the estimatePosition/trilaterate pure-function tests above.

func TestKalmanUpdateAveragesWhenEquallyConfident(t *testing.T) {
	// Predicted variance == measurement variance (dt=0, so no growth) ->
	// gain=0.5 -> the plain average of the old estimate and the measurement.
	est, _ := kalmanUpdate(0.60, posMeasurementVariance, 0.56, 0)
	if want := (0.60 + 0.56) / 2; !approxEqual(est, want) {
		t.Errorf("estimate = %v, want %v", est, want)
	}
}

func TestKalmanUpdateVarianceShrinksOnUpdate(t *testing.T) {
	_, newVar := kalmanUpdate(0.60, posMeasurementVariance, 0.56, 0)
	if newVar >= posMeasurementVariance {
		t.Errorf("variance after update = %v, want less than the prior %v (a measurement should increase confidence)", newVar, posMeasurementVariance)
	}
}

func TestKalmanUpdateTrustsMeasurementAfterLongGap(t *testing.T) {
	// An hour of silence inflates the predicted variance far past the
	// measurement's, so the gain approaches 1 and the new reading dominates
	// — the same spirit as the old fixed-alpha version's hard reset after a
	// stale gap, but as an emergent, gradual property instead of a snap.
	est, _ := kalmanUpdate(0.60, posMeasurementVariance, 0.52, 3600)
	if math.Abs(est-0.52) > 1e-3 {
		t.Errorf("estimate after a long gap = %v, want very close to the new measurement 0.52", est)
	}
}

func TestKalmanUpdateBarelyMovesForATinyGap(t *testing.T) {
	// The flip side: a gap far shorter than the process noise's timescale
	// should barely nudge the gain away from the equal-confidence case.
	est, _ := kalmanUpdate(0.60, posMeasurementVariance, 0.52, 0.01)
	if math.Abs(est-0.56) > 0.01 {
		t.Errorf("estimate after a 10ms gap = %v, want close to the dt=0 average 0.56", est)
	}
}

// The filter's state lives on the Tracker/assetTrack, so these go through
// Observe rather than calling kalmanUpdate directly.

func TestPositionBootstrapsFromFirstSighting(t *testing.T) {
	tr, _ := newTestTracker()
	tr.Observe(1, gwA, -60) // first-ever estimate: nothing to blend with yet
	z := gatewayZone[gwA]
	if v := findAsset(t, tr, 1); !approxEqual(v.X, z.GwX) || !approxEqual(v.Y, z.GwY) {
		t.Fatalf("first estimate = (%v,%v), want gwA's own position (%v,%v) untouched", v.X, v.Y, z.GwX, z.GwY)
	}
	if v := findAsset(t, tr, 1); !approxEqualTol(v.Lat, z.Lat, 1e-9) || !approxEqualTol(v.Lon, z.Lon, 1e-9) {
		t.Errorf("first estimate lat/lon = (%v,%v), want gwA's (%v,%v)", v.Lat, v.Lon, z.Lat, z.Lon)
	}
}

func TestPositionBlendsSubsequentSighting(t *testing.T) {
	tr, _ := newTestTracker()
	tr.Observe(1, gwA, -60)
	tr.Observe(1, gwB, -60) // raw centroid is now the A-B midpoint; dt=0 since the test clock hasn't moved
	v := findAsset(t, tr, 1)
	ax, ay := gwM(gwA)
	bx, by := gwM(gwB)
	wantXM, _ := kalmanUpdate(ax, posMeasurementVariance, (ax+bx)/2, 0)
	wantYM, _ := kalmanUpdate(ay, posMeasurementVariance, (ay+by)/2, 0)
	wantX, wantY := metresToMap(wantXM, wantYM)
	if !approxEqual(v.X, wantX) || !approxEqual(v.Y, wantY) {
		t.Errorf("position = (%v,%v), want the Kalman-blended (%v,%v), not the raw midpoint", v.X, v.Y, wantX, wantY)
	}
}

func TestPositionTrustsNewSightingAfterLongGap(t *testing.T) {
	tr, now := newTestTracker()
	tr.Observe(1, gwA, -60) // position settles on gwA
	*now = now.Add(1 * time.Hour)
	tr.Observe(1, gwB, -80)
	v := findAsset(t, tr, 1)
	// After an hour of silence the filter should trust the new sighting
	// almost outright, landing close to gwB's own position rather than
	// still dragging in the now very stale gwA-derived estimate.
	z := gatewayZone[gwB]
	// "Very close" = within 2% of the A-B distance (the gain after an hour is
	// ~0.99, not exactly 1).
	ax, ay := gwM(gwA)
	limit := 0.02 * math.Hypot(z.xM-ax, z.yM-ay)
	if math.Hypot((v.X-z.GwX)*mapWidthM, (v.Y-z.GwY)*mapHeightM) > limit {
		t.Errorf("position after a 1h gap = (%v,%v), want within %.1f m of gwB's own position (%v,%v)", v.X, v.Y, limit, z.GwX, z.GwY)
	}
}

func TestProximityHint(t *testing.T) {
	cases := []struct {
		ema  float64
		want string
	}{
		{-40, "very close"},
		{-55, "very close"},
		{-56, "nearby"},
		{-75, "nearby"},
		{-76, "in the area"},
	}
	for _, c := range cases {
		if got := proximityHint(c.ema); got != c.want {
			t.Errorf("proximityHint(%v) = %q, want %q", c.ema, got, c.want)
		}
	}
}

func TestTrilaterationIsEMAFiltered(t *testing.T) {
	tr, now := newTestTracker()
	a := &assetTrack{readings: map[string]*reading{
		gwA: {ema: -60, lastSeen: *now},
		gwC: {ema: -65, lastSeen: *now},
		gwB: {ema: -70, lastSeen: *now},
	}}
	tr.tracks[1] = a
	a.updateTrilateration(*now) // bootstraps from the raw solution
	x0, y0, _ := trilaterate(a.readings, *now)
	if !approxEqual(a.triX, x0) || !approxEqual(a.triY, y0) {
		t.Fatalf("first tri = (%v,%v), want raw (%v,%v)", a.triX, a.triY, x0, y0)
	}

	a.readings[gwB].ema = -80 // shift the raw solution
	x1, y1, _ := trilaterate(a.readings, *now)
	a.updateTrilateration(*now)
	wantX, wantY := 0.9*x0+0.1*x1, 0.9*y0+0.1*y1
	if !approxEqual(a.triX, wantX) || !approxEqual(a.triY, wantY) {
		t.Errorf("tri = (%v,%v), want 0.9*old+0.1*new (%v,%v)", a.triX, a.triY, wantX, wantY)
	}
	wantMX, wantMY := metresToMap(wantX, wantY)
	if v := findAsset(t, tr, 1); !v.HasTrilateration || !approxEqual(v.TriX, wantMX) || !approxEqual(v.TriY, wantMY) {
		t.Errorf("view tri = (%v,%v,%v), want filtered (%v,%v)", v.TriX, v.TriY, v.HasTrilateration, wantMX, wantMY)
	}
}

// geo.go: the map's corners must land on 0..1 exactly, and lat/lon must
// survive a round trip through metres.
func TestGeoMapCornersAndRoundTrip(t *testing.T) {
	x, y := metresToMap(latLonToMetres(mapBounds.North, mapBounds.West))
	if !approxEqual(x, 0) || !approxEqual(y, 0) {
		t.Errorf("top-left = (%v,%v), want (0,0)", x, y)
	}
	x, y = metresToMap(latLonToMetres(mapBounds.South, mapBounds.East))
	if !approxEqual(x, 1) || !approxEqual(y, 1) {
		t.Errorf("bottom-right = (%v,%v), want (1,1)", x, y)
	}
	lat, lon := metresToLatLon(latLonToMetres(60.1513, 24.8918))
	if !approxEqualTol(lat, 60.1513, 1e-9) || !approxEqualTol(lon, 24.8918, 1e-9) {
		t.Errorf("round trip = (%v,%v), want (60.1513,24.8918)", lat, lon)
	}
	// Sanity-check the scale: the map is ~528 m wide and ~756 m tall.
	if !approxEqualTol(mapWidthM, 528, 5) || !approxEqualTol(mapHeightM, 756, 5) {
		t.Errorf("map size = %.1f x %.1f m, want ~528 x ~756", mapWidthM, mapHeightM)
	}
}

// Every gateway must sit on the map, with its sector overlay inside it.
func TestZonesDerivedGeometryOnMap(t *testing.T) {
	for _, z := range zones {
		if z.GwX < 0 || z.GwX > 1 || z.GwY < 0 || z.GwY > 1 {
			t.Errorf("%s: gateway (%v,%v) is off the map; check its Lat/Lon", z.Name, z.GwX, z.GwY)
		}
		if z.X < 0 || z.Y < 0 || z.X+z.W > 1+1e-9 || z.Y+z.H > 1+1e-9 || z.W <= 0 || z.H <= 0 {
			t.Errorf("%s: sector (%v,%v,%v,%v) not inside the map", z.Name, z.X, z.Y, z.W, z.H)
		}
	}
}
