package main

import (
	"math"
	"testing"
	"time"
)

const (
	gwA = "ac233fc26fb0" // aallonmurtaja
	gwB = "ac233fc270d4" // clubhouse etela
	gwC = "ac233fc26fad" // kalastus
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

// rssiForMapPoint creates an integer RSSI observation for a known map point
// under the default radio model. Position tests use it instead of arbitrary
// equal RSSIs: equal ranges from the real, unevenly spaced gateways describe
// incompatible circles and must now be rejected by the quality gate.
func rssiForMapPoint(x, y float64, mac string) int {
	gx, gy := gwM(mac)
	d := math.Max(math.Hypot(x-gx, y-gy), minDistanceM)
	return int(math.Round(distanceToRSSI(d)))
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
	if got := findAsset(t, tr, 1).Zone; got != "aallonmurtaja" {
		t.Errorf("zone = %q, want aallonmurtaja (3 dBm is under the 4 dBm margin)", got)
	}
}

func TestHysteresisFlipsAtMargin(t *testing.T) {
	tr, _ := newTestTracker()
	tr.Observe(1, gwA, -60)
	tr.Observe(1, gwB, -56) // exactly 4 dBm louder — takes over
	if got := findAsset(t, tr, 1).Zone; got != "clubhouse etela" {
		t.Errorf("zone = %q, want clubhouse etela (4 dBm meets the margin)", got)
	}
}

func TestHysteresisFlipsAsChallengerEMAClimbs(t *testing.T) {
	tr, _ := newTestTracker()
	tr.Observe(1, gwA, -60)
	tr.Observe(1, gwB, -57) // ema -57: under margin, stays
	if got := findAsset(t, tr, 1).Zone; got != "aallonmurtaja" {
		t.Fatalf("zone = %q, want aallonmurtaja before margin met", got)
	}
	tr.Observe(1, gwB, -50) // ema = 0.3*(-50)+0.7*(-57) = -54.9: beats -56
	if got := findAsset(t, tr, 1).Zone; got != "clubhouse etela" {
		t.Errorf("zone = %q, want clubhouse etela once EMA clears the margin", got)
	}
}

func TestStaleCurrentZoneSwitchesWithoutMargin(t *testing.T) {
	tr, now := newTestTracker()
	tr.Observe(1, gwA, -60)
	*now = now.Add(6 * time.Second) // gwA's reading falls out of the freshness window
	tr.Observe(1, gwB, -80)         // much quieter, but the only fresh gateway
	if got := findAsset(t, tr, 1).Zone; got != "clubhouse etela" {
		t.Errorf("zone = %q, want clubhouse etela (stale owner loses without margin)", got)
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
	if v.Zone != "aallonmurtaja" {
		t.Errorf("last-seen zone = %q, want aallonmurtaja (never delete last-seen info)", v.Zone)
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

func TestNeverSeenAssetHasNoPosition(t *testing.T) {
	tr, _ := newTestTracker()
	if v := findAsset(t, tr, 2); v.HasRobust { // trolley, never observed
		t.Errorf("HasRobust = true for a never-seen asset, want false")
	}
}

func TestRSSIToDistanceLouderIsCloser(t *testing.T) {
	if d1, d2 := rssiToDistance(-40), rssiToDistance(-80); d1 >= d2 {
		t.Errorf("rssiToDistance(-40) = %v, rssiToDistance(-80) = %v, want the louder reading closer", d1, d2)
	}
}

// trilaterate is the raw, single-shot solver (no filtering), so these
// exercise it directly rather than through Tracker.Observe.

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

func TestTrilaterateRequiresTimeCoherentAnchors(t *testing.T) {
	now := time.Now()
	ax, ay := gwM(gwA)
	pointX, pointY := ax+1.1, ay
	readingAt := func(gw string, sampleAt time.Time) *reading {
		gx, gy := gwM(gw)
		d := math.Max(math.Hypot(pointX-gx, pointY-gy), minDistanceM)
		return &reading{ema: distanceToRSSI(d), lastSeen: now, sampleAt: sampleAt, txPowerRef: txPowerRef}
	}
	readings := map[string]*reading{
		gwA: readingAt(gwA, now),
		gwB: readingAt(gwB, now.Add(-maxAnchorSkew-time.Millisecond)),
		gwC: readingAt(gwC, now),
	}
	if got := len(freshAnchors(readings, now)); got != 2 {
		t.Fatalf("synchronized anchors = %d, want 2 after excluding a sample beyond the %s skew", got, maxAnchorSkew)
	}
	if _, _, ok := trilaterate(readings, now); ok {
		t.Error("trilaterate accepted samples made too far apart in time")
	}
}

func TestSolvePositionDoesNotDependOnAnchorOrder(t *testing.T) {
	const wantX, wantY = 30.0, 40.0
	pts := []anchor{
		{x: 0, y: 0, d: math.Hypot(wantX, wantY)},
		{x: 100, y: 0, d: math.Hypot(wantX-100, wantY)},
		{x: 0, y: 100, d: math.Hypot(wantX, wantY-100)},
		{x: 100, y: 100, d: math.Hypot(wantX-100, wantY-100)},
	}
	e1, ok := solvePosition(pts)
	if !ok {
		t.Fatal("first solve failed")
	}
	pts[0], pts[3] = pts[3], pts[0]
	e2, ok := solvePosition(pts)
	if !ok {
		t.Fatal("reordered solve failed")
	}
	if math.Hypot(e1.x-wantX, e1.y-wantY) > 1e-5 || math.Hypot(e2.x-e1.x, e2.y-e1.y) > 1e-5 {
		t.Errorf("order changed solve: first=(%.6f,%.6f), reordered=(%.6f,%.6f), want (%.1f,%.1f)", e1.x, e1.y, e2.x, e2.y, wantX, wantY)
	}
}

func TestPositionQualityRejectsPoorGeometryAndResidual(t *testing.T) {
	// The real gateway cluster is poorly conditioned at the map's northwest.
	farX, farY := 50.0, 50.0
	var clustered []anchor
	for _, gw := range []string{gwA, gwB, gwC} {
		x, y := gwM(gw)
		clustered = append(clustered, anchor{x: x, y: y, d: math.Hypot(farX-x, farY-y)})
	}
	e, ok := solvePosition(clustered)
	if ok && e.usable() {
		t.Errorf("clustered far estimate = %+v ok=%v, want poor geometry rejected", e, ok)
	}

	// These three ranges cannot describe one point despite well-spread anchors.
	inconsistent := []anchor{{0, 0, 42}, {100, 0, 76}, {0, 100, 1}}
	e, ok = solvePosition(inconsistent)
	if !ok || e.usable() {
		t.Errorf("inconsistent estimate = %+v ok=%v, want high residual rejected", e, ok)
	}
}

func TestObserveAtFallsBackFromBadGatewayClock(t *testing.T) {
	tr, now := newTestTracker()
	badClock := now.Add(-maxGatewayClockDrift - time.Second)
	tr.ObserveAt(1, gwA, -60, -59, badClock)
	if got := tr.tracks[1].readings[gwA].sampleAt; !got.Equal(*now) {
		t.Errorf("bad source clock sample time = %v, want receipt time %v", got, *now)
	}

	*now = now.Add(time.Second)
	observed := now.Add(-500 * time.Millisecond)
	tr.ObserveAt(1, gwA, -60, -59, observed)
	if got := tr.tracks[1].readings[gwA].sampleAt; !got.Equal(observed) {
		t.Errorf("near source clock sample time = %v, want %v", got, observed)
	}
}

func TestGatewayCalibrationAffectsDistance(t *testing.T) {
	z := &Zone{RSSIOffsetDB: 3, PathLossN: 2.2}
	r := &reading{ema: -70, txPowerRef: -60}
	got := calibratedDistance(z, r)
	want := rssiToDistanceModel(-67, -60, 2.2)
	if !approxEqualTol(got, want, 1e-9) {
		t.Errorf("calibrated distance = %v, want %v", got, want)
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

// rawPosition falls back gracefully below 3 gateways, so an asset always
// gets a position.

func TestRawPositionOneGatewayIsTheGateway(t *testing.T) {
	now := time.Now()
	x, y, n, ok := rawPosition(map[string]*reading{gwA: {ema: -70, lastSeen: now}}, now)
	ax, ay := gwM(gwA)
	if !ok || n != 1 || !approxEqual(x, ax) || !approxEqual(y, ay) {
		t.Errorf("rawPosition = (%v,%v,n=%v,ok=%v), want gwA's own position (%v,%v), n=1", x, y, n, ok, ax, ay)
	}
}

func TestRawPositionTwoGatewaysSitsNearerTheLouder(t *testing.T) {
	now := time.Now()
	readings := map[string]*reading{
		gwA: {ema: -60, lastSeen: now},
		gwB: {ema: -75, lastSeen: now},
	}
	x, y, n, ok := rawPosition(readings, now)
	if !ok || n != 2 {
		t.Fatalf("n=%v ok=%v, want 2 gateways", n, ok)
	}
	ax, ay := gwM(gwA)
	bx, by := gwM(gwB)
	dA, dB := rssiToDistance(-60), rssiToDistance(-75)
	wantX, wantY := ax+dA/(dA+dB)*(bx-ax), ay+dA/(dA+dB)*(by-ay)
	if !approxEqual(x, wantX) || !approxEqual(y, wantY) {
		t.Errorf("rawPosition = (%v,%v), want (%v,%v) on the line, split by distance", x, y, wantX, wantY)
	}
	if math.Hypot(x-ax, y-ay) >= math.Hypot(x-bx, y-by) {
		t.Error("point is not nearer the louder gateway gwA")
	}
}

func TestRawPositionNoGatewaysHasNoPosition(t *testing.T) {
	now := time.Now()
	stale := map[string]*reading{gwA: {ema: -60, lastSeen: now.Add(-posFreshWindow - time.Second)}}
	if _, _, _, ok := rawPosition(stale, now); ok {
		t.Error("ok = true with only a stale reading, want false")
	}
}

// An asset gets a live position only while 3+ gateways hear it. Before its
// first 3-gateway fix it has none; after one, dropping below 3 gateways (or
// going offline) keeps that position as the previous known location, not
// live.
func TestPositionLiveWithThreeGatewaysElsePreviousKnown(t *testing.T) {
	tr, now := newTestTracker()
	step := func() { *now = now.Add(100 * time.Millisecond) }
	ax, ay := gwM(gwA)
	pointX, pointY := ax+1.1, ay

	tr.Observe(1, gwA, rssiForMapPoint(pointX, pointY, gwA))
	step()
	tr.Observe(1, gwB, rssiForMapPoint(pointX, pointY, gwB))
	if v := findAsset(t, tr, 1); v.HasRobust || v.RobLive || v.RobGateways != 2 {
		t.Errorf("2 gateways, never 3: has=%v live=%v gateways=%d, want no position", v.HasRobust, v.RobLive, v.RobGateways)
	}
	if tr.tracks[1].robust.ok {
		t.Error("robust filter was fed a 1-2 gateway point, want only trilaterated points")
	}

	step()
	tr.Observe(1, gwC, rssiForMapPoint(pointX, pointY, gwC))
	live := findAsset(t, tr, 1)
	if !live.HasRobust || !live.RobLive || live.RobGateways != 3 || !live.RobAt.Equal(*now) {
		t.Fatalf("3 gateways: has=%v live=%v gateways=%d at=%v, want a live position at %v",
			live.HasRobust, live.RobLive, live.RobGateways, live.RobAt, *now)
	}
	fixAt := *now

	// Only gwA keeps hearing it; gwB and gwC age out.
	*now = now.Add(posFreshWindow + time.Second)
	tr.Observe(1, gwA, rssiForMapPoint(pointX, pointY, gwA))
	v := findAsset(t, tr, 1)
	if !v.HasRobust || v.RobLive || v.RobGateways != 1 || !approxEqual(v.RobX, live.RobX) || !approxEqual(v.RobY, live.RobY) || !v.RobAt.Equal(fixAt) {
		t.Errorf("back to 1 gateway: has=%v live=%v at (%v,%v) from %v, want the previous position (%v,%v) from %v, not live",
			v.HasRobust, v.RobLive, v.RobX, v.RobY, v.RobAt, live.RobX, live.RobY, fixAt)
	}

	// Offline: still the previous known location.
	*now = now.Add(staleAfter + time.Minute)
	if v := findAsset(t, tr, 1); v.Online || !v.HasRobust || v.RobLive || !approxEqual(v.RobX, live.RobX) {
		t.Errorf("offline: online=%v has=%v live=%v x=%v, want previous position %v kept", v.Online, v.HasRobust, v.RobLive, v.RobX, live.RobX)
	}

	// 3 gateways again: live.
	for _, gw := range []string{gwA, gwB, gwC} {
		step()
		tr.Observe(1, gw, rssiForMapPoint(pointX, pointY, gw))
	}
	if v := findAsset(t, tr, 1); !v.RobLive || !v.RobAt.Equal(*now) {
		t.Errorf("3 gateways again: live=%v at=%v, want live at %v", v.RobLive, v.RobAt, *now)
	}
}
