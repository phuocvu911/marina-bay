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
	gwD = "ac233fc26fb8" // clubhouse pohjoinen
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

// Zone resolution and position estimation smooth the same raw RSSI with
// opposite intent, so each (asset, gateway) reading carries two EMAs. These
// three tests guard that split: collapsing it back onto a single alpha, or
// wiring a consumer to the wrong field, fails here rather than quietly
// degrading one of the two features.

func TestPositionEMAIsHeavierThanZoneEMA(t *testing.T) {
	if posEMAAlpha >= zoneEMAAlpha {
		t.Fatalf("posEMAAlpha = %v, zoneEMAAlpha = %v: position needs the heavier smoothing of the two",
			posEMAAlpha, zoneEMAAlpha)
	}
}

func TestObserveKeepsBothEMAsIndependently(t *testing.T) {
	tr, _ := newTestTracker()
	tr.Observe(1, gwA, -80)
	tr.Observe(1, gwA, -40) // a 40 dB step: the asset was just picked up

	r := tr.tracks[1].readings[gwA]
	wantZone := zoneEMAAlpha*-40 + (1-zoneEMAAlpha)*-80
	wantPos := posEMAAlpha*-40 + (1-posEMAAlpha)*-80
	if !approxEqualTol(r.zoneEMA, wantZone, 1e-9) {
		t.Errorf("zoneEMA = %v, want %v", r.zoneEMA, wantZone)
	}
	if !approxEqualTol(r.posEMA, wantPos, 1e-9) {
		t.Errorf("posEMA = %v, want %v", r.posEMA, wantPos)
	}
	// The property the two alphas exist for, independent of their values: one
	// step moves the zone EMA much further than the position EMA.
	if math.Abs(r.zoneEMA+80) <= math.Abs(r.posEMA+80) {
		t.Errorf("one step moved zoneEMA %.1f dB and posEMA %.1f dB; the zone EMA has to react faster",
			math.Abs(r.zoneEMA+80), math.Abs(r.posEMA+80))
	}
}

// Distances must come from posEMA. Reading zoneEMA here would feed
// trilateration a barely-smoothed RSSI and put metres of noise into every fix.
func TestFreshAnchorsMeasureDistanceFromPositionEMA(t *testing.T) {
	now := time.Now()
	pts := freshAnchors(map[string]*reading{
		gwA: {zoneEMA: -40, posEMA: -80, lastSeen: now},
	}, now)

	if len(pts) != 1 {
		t.Fatalf("got %d anchors, want 1", len(pts))
	}
	want := rssiToDistance(-80)
	if !approxEqualTol(pts[0].d, want, 1e-9) {
		t.Errorf("anchor distance = %.1f m, want %.1f m from posEMA (zoneEMA would give %.1f m)",
			pts[0].d, want, rssiToDistance(-40))
	}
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

// Bad geometry and weak anchors. Both of these come straight out of the
// 2026-12-07 marina recording, where the trolley's fix wandered because the
// solver accepted constellations and readings it had no business accepting.

// Near-collinear, as opposed to the exactly-collinear case below. This is the
// gap the old |det| < 1e-9 guard left wide open: these three anchors are 12 m
// off a 400 m straight line, which conditions at 33-83 and would amplify any
// distance error enormously, yet det is about 9.2e7 — nine orders of
// magnitude above that threshold, so the old check waved it straight through.
//
// Fake gateways rather than real ones on purpose. With the corrected gateway
// positions no real constellation is ill-conditioned any more (every triple
// scores 1.4-6.8), so this guard is a safety net for a future registry edit
// or an added gateway, not something today's registry trips.
func TestSolveAnchorsRefusesIllConditionedConstellation(t *testing.T) {
	now := time.Now()
	fake := map[string]*Zone{
		"fakenear1": {Name: "fakenear1", xM: 50, yM: 200},
		"fakenear2": {Name: "fakenear2", xM: 250, yM: 200},
		"fakenear3": {Name: "fakenear3", xM: 450, yM: 212},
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
		"fakenear1": {posEMA: -50, lastSeen: now},
		"fakenear2": {posEMA: -55, lastSeen: now},
		"fakenear3": {posEMA: -60, lastSeen: now},
	}
	if x, y, ok := trilaterate(readings, now); ok {
		t.Errorf("trilaterate = (%.1f,%.1f), ok=true; want refused: these anchors are nearly in a line", x, y)
	}
}

// The refusal must be specific to bad geometry, not a blanket ban: the other
// constellations have to keep solving or position estimation stops entirely.
func TestSolveAnchorsAcceptsEverySoundConstellation(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		name string
		gws  []string
	}{
		{"gwA+gwC+gwB", []string{gwA, gwC, gwB}},
		{"gwA+gwC+gwD", []string{gwA, gwC, gwD}},
		{"gwA+gwB+gwD", []string{gwA, gwB, gwD}},
		{"gwC+gwB+gwD", []string{gwC, gwB, gwD}},
		{"all four", []string{gwA, gwB, gwC, gwD}},
	} {
		readings := map[string]*reading{}
		for i, gw := range c.gws {
			readings[gw] = &reading{posEMA: -60 - float64(i), lastSeen: now}
		}
		// Every real constellation must keep solving. The conditioning guard
		// is there for bad geometry, and with the corrected gateway positions
		// this registry has none — if one of these starts failing, either the
		// registry moved a gateway into a line or the cap is too tight.
		if _, _, ok := trilaterate(readings, now); !ok {
			t.Errorf("%s: ok = false, want a solution — no real constellation should be refused", c.name)
		}
	}
}

// A gateway that can barely hear the beacon contributes noise dressed up as a
// distance. In the recording the gateway that only ever heard the trolley at
// -79..-81 dBm was also the one that completed the near-collinear triple.
func TestWeakAnchorsDoNotCarryDistance(t *testing.T) {
	now := time.Now()
	readings := map[string]*reading{
		gwA: {posEMA: -60, lastSeen: now},
		gwC: {posEMA: -65, lastSeen: now},
		gwD: {posEMA: minAnchorRSSI - 2, lastSeen: now}, // too faint to measure with
	}
	if n := len(strongAnchors(freshAnchors(readings, now))); n != 2 {
		t.Errorf("strongAnchors kept %d anchors, want 2 (the faint one carries no distance)", n)
	}
	// Two usable anchors left, so this is the 2-gateway case, not a solve.
	if _, _, n, ok := rawPosition(readings, now); !ok || n != 2 {
		t.Errorf("rawPosition n=%d ok=%v, want the 2-gateway fallback", n, ok)
	}
}

// The floor must not make a faintly-heard asset vanish from the map. The
// single-gateway fallback uses only the gateway's identity, never a distance,
// so "over by this gateway" survives a weak reading intact.
func TestFaintlyHeardAssetStillGetsAPosition(t *testing.T) {
	now := time.Now()
	readings := map[string]*reading{
		gwA: {posEMA: minAnchorRSSI - 10, lastSeen: now},
	}
	x, y, n, ok := rawPosition(readings, now)
	if !ok || n != 1 {
		t.Fatalf("rawPosition n=%d ok=%v, want the gateway's own position", n, ok)
	}
	ax, ay := gwM(gwA)
	if !approxEqual(x, ax) || !approxEqual(y, ay) {
		t.Errorf("rawPosition = (%v,%v), want gwA's own position (%v,%v)", x, y, ax, ay)
	}
}

// trilaterate is the raw, single-shot solver (no filtering), so these
// exercise it directly rather than through Tracker.Observe.

func TestSolveAnchorsRecoversKnownPoint(t *testing.T) {
	// A point with an exact, hand-computed distance to three real gateways,
	// so the solve has to return it exactly, not just approximately.
	// Placed 20 m east and 15 m south of gwA, so it's metres away from every
	// gateway wherever the registry puts them.
	//
	// gwD rather than gwB: {gwA, gwB, gwC} enclose only 73 m² and condition
	// at 11-29, so solveAnchors now refuses them (see
	// TestSolveAnchorsRefusesIllConditionedConstellation). Exact distances
	// would still solve exactly there — conditioning only bites once there is
	// error to amplify — but the solver is not reachable with that triple any
	// more, and the point of this test is the algebra, not the geometry.
	// Built as anchors and handed straight to solveAnchors, rather than as
	// readings through trilaterate. This is a test of the algebra, and it has
	// to stay independent of the path-loss constants: under the present
	// (known wrong) calibration a true 25 m maps to -94 dBm, which the
	// minAnchorRSSI floor correctly refuses, so the same test routed through
	// trilaterate would measure calibration rather than arithmetic. The floor
	// and the freshness window have their own tests.
	ax, ay := gwM(gwA)
	wantX, wantY := ax+20, ay+15
	anchorAt := func(mac string) anchor {
		gx, gy := gwM(mac)
		return anchor{gx, gy, math.Hypot(wantX-gx, wantY-gy), -60}
	}

	x, y, ok := solveAnchors([]anchor{anchorAt(gwA), anchorAt(gwC), anchorAt(gwD)})
	if !ok {
		t.Fatal("ok = false, want true")
	}
	const epsilon = 1e-6
	if math.Abs(x-wantX) > epsilon || math.Abs(y-wantY) > epsilon {
		t.Errorf("solveAnchors = (%v,%v), want (%v,%v)", x, y, wantX, wantY)
	}
}

func TestTrilaterateNeedsAtLeastThreeAnchors(t *testing.T) {
	now := time.Now()
	readings := map[string]*reading{
		gwA: {posEMA: -60, lastSeen: now},
		gwB: {posEMA: -60, lastSeen: now},
	}
	if _, _, ok := trilaterate(readings, now); ok {
		t.Error("ok = true with only 2 fresh anchors, want false (linearized system is a line, not a point)")
	}
}

func TestTrilaterateIgnoresStaleReadings(t *testing.T) {
	now := time.Now()
	readings := map[string]*reading{
		gwA: {posEMA: -60, lastSeen: now.Add(-16 * time.Second)}, // outside posFreshWindow
		gwB: {posEMA: -60, lastSeen: now},
		gwC: {posEMA: -60, lastSeen: now},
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
		"faketri1": {posEMA: -50, lastSeen: now},
		"faketri2": {posEMA: -55, lastSeen: now},
		"faketri3": {posEMA: -60, lastSeen: now},
	}
	if _, _, ok := trilaterate(readings, now); ok {
		t.Error("ok = true with collinear anchors, want false (system is singular)")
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
	x, y, n, ok := rawPosition(map[string]*reading{gwA: {posEMA: -70, lastSeen: now}}, now)
	ax, ay := gwM(gwA)
	if !ok || n != 1 || !approxEqual(x, ax) || !approxEqual(y, ay) {
		t.Errorf("rawPosition = (%v,%v,n=%v,ok=%v), want gwA's own position (%v,%v), n=1", x, y, n, ok, ax, ay)
	}
}

func TestRawPositionTwoGatewaysSitsNearerTheLouder(t *testing.T) {
	now := time.Now()
	readings := map[string]*reading{
		gwA: {posEMA: -60, lastSeen: now},
		gwB: {posEMA: -75, lastSeen: now},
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
	stale := map[string]*reading{gwA: {posEMA: -60, lastSeen: now.Add(-posFreshWindow - time.Second)}}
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

	tr.Observe(1, gwA, -65)
	step()
	tr.Observe(1, gwB, -65)
	if v := findAsset(t, tr, 1); v.HasRobust || v.RobLive || v.RobGateways != 2 {
		t.Errorf("2 gateways, never 3: has=%v live=%v gateways=%d, want no position", v.HasRobust, v.RobLive, v.RobGateways)
	}
	if tr.tracks[1].robust.ok {
		t.Error("robust filter was fed a 1-2 gateway point, want only trilaterated points")
	}

	step()
	tr.Observe(1, gwC, -65)
	live := findAsset(t, tr, 1)
	if !live.HasRobust || !live.RobLive || live.RobGateways != 3 || !live.RobAt.Equal(*now) {
		t.Fatalf("3 gateways: has=%v live=%v gateways=%d at=%v, want a live position at %v",
			live.HasRobust, live.RobLive, live.RobGateways, live.RobAt, *now)
	}
	fixAt := *now

	// Only gwA keeps hearing it; gwB and gwC age out.
	*now = now.Add(posFreshWindow + time.Second)
	tr.Observe(1, gwA, -65)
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
		tr.Observe(1, gw, -65)
	}
	if v := findAsset(t, tr, 1); !v.RobLive || !v.RobAt.Equal(*now) {
		t.Errorf("3 gateways again: live=%v at=%v, want live at %v", v.RobLive, v.RobAt, *now)
	}
}

// solveAnchors' weighted refinement: exact distances still give the exact
// point, and a far gateway with a bad distance pulls the result less than in
// the unweighted solve.
func TestWeightedSolveExactDistances(t *testing.T) {
	tx, ty := 290.0, 560.0
	var pts []anchor
	for _, mac := range []string{gwA, gwB, gwC, "ac233fc26fb8"} {
		x, y := gwM(mac)
		pts = append(pts, anchor{x: x, y: y, d: math.Hypot(tx-x, ty-y)})
	}
	x, y, ok := solveAnchors(pts)
	if !ok || math.Hypot(x-tx, y-ty) > 0.05 {
		t.Errorf("solveAnchors = (%v,%v,%v), want (%v,%v)", x, y, ok, tx, ty)
	}
}

func TestWeightedSolveDiscountsFarNoisyGateway(t *testing.T) {
	// Beacon right next to gateway 0; gateway 3 is far and its distance is
	// 40% too long (a few dB of noise at range).
	pts := []anchor{
		{x: 0, y: 0}, {x: 40, y: 0}, {x: 0, y: 40}, {x: 60, y: 60},
	}
	tx, ty := 3.0, 4.0
	for i := range pts {
		pts[i].d = math.Hypot(tx-pts[i].x, ty-pts[i].y)
	}
	pts[3].d *= 1.4

	lx, ly, ok := solveAnchorsLinear(pts)
	if !ok {
		t.Fatal("linear solve failed")
	}
	wx, wy, ok := solveAnchors(pts)
	if !ok {
		t.Fatal("weighted solve failed")
	}
	lin, wtd := math.Hypot(lx-tx, ly-ty), math.Hypot(wx-tx, wy-ty)
	if wtd >= lin {
		t.Errorf("weighted error %.2f m, unweighted %.2f m: want weighting to reduce the far gateway's pull", wtd, lin)
	}
}

// Wildly inconsistent distances (no point fits them) must still give a
// finite position: if the refinement can't settle, the unweighted solution
// is kept.
func TestWeightedSolveFallsBackToLinear(t *testing.T) {
	pts := []anchor{{x: 0, y: 0, d: 1000}, {x: 10, y: 0, d: 1}, {x: 0, y: 10, d: 1}}
	x, y, ok := solveAnchors(pts)
	if !ok || math.IsNaN(x) || math.IsNaN(y) || math.IsInf(x, 0) || math.IsInf(y, 0) {
		t.Errorf("solveAnchors = (%v,%v,%v), want a finite point", x, y, ok)
	}
}
