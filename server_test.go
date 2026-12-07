package main

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The exact sample batch from the G1-E capture: one heartbeat, one sighting
// whose raw payload decodes to fleet UUID, minor 0 — not in the asset
// registry, so it's the fixture for "unregistered beacon" behaviour.
const sampleBatch = `[
  {"gateway":"ac233fc26fb0","timestamp":1782556716937,"seq":146},
  {"mac":"c3000076542a","timestamp":1782556717035,"rssi":-35,
   "raw":"AgEGGv9MAAIV4sVttd/7SNKwYND1pxCW4AAAAADF"}
]`

// ibeaconRaw builds the base64 advertising payload parseIBeacon expects, for
// a synthetic sighting of a specific (registered) minor — sampleBatch's real
// G1-E capture is pinned to minor 0, which isn't in the asset registry.
func ibeaconRaw(t *testing.T, uuidHex string, major, minor uint16, txPower int8) string {
	t.Helper()
	uuidBytes, err := hex.DecodeString(strings.ReplaceAll(uuidHex, "-", ""))
	if err != nil {
		t.Fatalf("bad UUID fixture %q: %v", uuidHex, err)
	}
	payload := []byte{0x4C, 0x00, 0x02, 0x15}
	payload = append(payload, uuidBytes...)
	payload = binary.BigEndian.AppendUint16(payload, major)
	payload = binary.BigEndian.AppendUint16(payload, minor)
	payload = append(payload, byte(txPower))
	adv := append([]byte{byte(len(payload) + 1), 0xFF}, payload...)
	return base64.StdEncoding.EncodeToString(adv)
}

func newTestServer() *httptest.Server {
	return httptest.NewServer(NewServer(NewTracker(), false).Routes())
}

// /api/version is what deploy.sh checks to prove the build it shipped is the
// one running, so it has to answer and it has to carry the stamped value.
func TestVersionEndpoint(t *testing.T) {
	ts := newTestServer()
	defer ts.Close()

	res, err := http.Get(ts.URL + "/api/version")
	if err != nil {
		t.Fatalf("GET /api/version: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/version status = %d, want 200", res.StatusCode)
	}
	var got map[string]string
	if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
		t.Fatalf("decode version: %v", err)
	}
	// Under `go test` the linker stamp is absent, so this is the default. The
	// point is that the field is wired to the variable deploy.sh sets, not
	// that it holds any particular string.
	if got["version"] != version {
		t.Errorf("version = %q, want %q (the build-stamped variable)", got["version"], version)
	}
	if got["version"] == "" {
		t.Error("version is empty; deploy.sh compares against it and would never match")
	}
}

func getAssets(t *testing.T, ts *httptest.Server, query string) []AssetView {
	t.Helper()
	res, err := http.Get(ts.URL + "/api/assets" + query)
	if err != nil {
		t.Fatalf("GET /api/assets: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/assets status = %d", res.StatusCode)
	}
	var views []AssetView
	if err := json.NewDecoder(res.Body).Decode(&views); err != nil {
		t.Fatalf("decode assets: %v", err)
	}
	return views
}

// sampleBatch's sighting is minor 0, which isn't in the asset registry — the
// gateway heartbeat must still land, but the beacon itself must not be
// tracked (it's not part of the fleet we care about).
func TestIngestUnregisteredBeaconNotTracked(t *testing.T) {
	ts := newTestServer()
	defer ts.Close()

	res, err := http.Post(ts.URL+"/ingest", "application/json", strings.NewReader(sampleBatch))
	if err != nil {
		t.Fatalf("POST /ingest: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST /ingest status = %d, want 200", res.StatusCode)
	}

	for _, v := range getAssets(t, ts, "") {
		if v.Minor == 0 {
			t.Errorf("unregistered minor 0 appeared in /api/assets: %+v, want it ignored", v)
		}
	}

	res, err = http.Get(ts.URL + "/api/gateways")
	if err != nil {
		t.Fatalf("GET /api/gateways: %v", err)
	}
	defer res.Body.Close()
	var gws []GatewayView
	if err := json.NewDecoder(res.Body).Decode(&gws); err != nil {
		t.Fatalf("decode gateways: %v", err)
	}
	for _, g := range gws {
		if g.MAC == "ac233fc26fb0" && g.SecondsSinceBeat < 0 {
			t.Error("gateway heartbeat missing even though the beacon sighting was dropped")
		}
	}
}

// A sighting of a beacon that *is* in the registry must still be tracked
// normally — the filter in handleIngest only drops unregistered minors.
func TestIngestRegisteredBeaconTracked(t *testing.T) {
	ts := newTestServer()
	defer ts.Close()

	batch := fmt.Sprintf(`[
	  {"gateway":"ac233fc26fb0","timestamp":1782556716937,"seq":146},
	  {"mac":"c3000076542a","timestamp":1782556717035,"rssi":-35,"raw":%q}
	]`, ibeaconRaw(t, fleetUUID, 1, 1, -59)) // minor 1 = cradle

	res, err := http.Post(ts.URL+"/ingest", "application/json", strings.NewReader(batch))
	if err != nil {
		t.Fatalf("POST /ingest: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST /ingest status = %d, want 200", res.StatusCode)
	}

	for _, v := range getAssets(t, ts, "") {
		if v.Minor == 1 {
			if v.Name != "cradle" || v.Zone != "aallonmurtaja" || !v.Online {
				t.Errorf("cradle view = %+v, want online in aallonmurtaja", v)
			}
			return
		}
	}
	t.Error("registered beacon (minor 1, cradle) missing from /api/assets")
}

func TestIngestGarbageStillReturns200(t *testing.T) {
	ts := newTestServer()
	defer ts.Close()

	res, err := http.Post(ts.URL+"/ingest", "application/json", strings.NewReader("not json at all"))
	if err != nil {
		t.Fatalf("POST /ingest: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("POST /ingest with garbage status = %d, want 200 so the gateway keeps sending", res.StatusCode)
	}
}

// An oversized body must not be buffered whole, and must not take the tracker
// down with it — the next gateway to report has to still get through.
func TestIngestCapsBodySize(t *testing.T) {
	ts := newTestServer()
	defer ts.Close()

	huge := strings.NewReader(strings.Repeat("x", maxIngestBytes*2))
	if res, err := http.Post(ts.URL+"/ingest", "application/json", huge); err == nil {
		res.Body.Close()
	}

	batch := fmt.Sprintf(`[
	  {"gateway":"ac233fc26fb0","timestamp":1782556716937,"seq":146},
	  {"mac":"c3000076542a","timestamp":1782556717035,"rssi":-35,"raw":%q}
	]`, ibeaconRaw(t, fleetUUID, 1, 1, -59)) // minor 1 = cradle, a registered asset

	res, err := http.Post(ts.URL+"/ingest", "application/json", strings.NewReader(batch))
	if err != nil {
		t.Fatalf("POST /ingest after an oversized body: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status after an oversized body = %d, want 200", res.StatusCode)
	}
	for _, v := range getAssets(t, ts, "") {
		if v.Minor == 1 {
			return
		}
	}
	t.Error("gateway could not ingest after an oversized body")
}

// Timeouts are the only thing standing between an open port and a connection
// that is held forever, so an unset one is a real regression.
func TestHTTPServerSetsTimeouts(t *testing.T) {
	srv := NewServer(NewTracker(), false).HTTPServer(":0")
	for _, c := range []struct {
		name string
		got  time.Duration
	}{
		{"ReadHeaderTimeout", srv.ReadHeaderTimeout},
		{"ReadTimeout", srv.ReadTimeout},
		{"WriteTimeout", srv.WriteTimeout},
		{"IdleTimeout", srv.IdleTimeout},
	} {
		if c.got <= 0 {
			t.Errorf("%s = %v, want a positive timeout", c.name, c.got)
		}
	}
	if srv.Handler == nil {
		t.Error("HTTPServer returned no handler")
	}
}

func TestAssetsQueryFilter(t *testing.T) {
	ts := newTestServer()
	defer ts.Close()

	views := getAssets(t, ts, "?q=crad")
	if len(views) != 1 || views[0].Name != "cradle" {
		t.Fatalf("q=crad returned %+v, want just cradle", views)
	}

	if views := getAssets(t, ts, "?q=CRAD"); len(views) != 1 {
		t.Errorf("filter should be case-insensitive, q=CRAD returned %+v", views)
	}

	if views := getAssets(t, ts, "?q=nosuchasset"); len(views) != 0 {
		t.Errorf("q=nosuchasset returned %+v, want empty", views)
	}
}

func TestGatewaysHeartbeat(t *testing.T) {
	ts := newTestServer()
	defer ts.Close()

	res, err := http.Post(ts.URL+"/ingest", "application/json", strings.NewReader(sampleBatch))
	if err != nil {
		t.Fatalf("POST /ingest: %v", err)
	}
	res.Body.Close()

	res, err = http.Get(ts.URL + "/api/gateways")
	if err != nil {
		t.Fatalf("GET /api/gateways: %v", err)
	}
	defer res.Body.Close()
	var gws []GatewayView
	if err := json.NewDecoder(res.Body).Decode(&gws); err != nil {
		t.Fatalf("decode gateways: %v", err)
	}
	if len(gws) != len(zones) {
		t.Fatalf("got %d gateways, want %d", len(gws), len(zones))
	}
	for _, g := range gws {
		beat := g.SecondsSinceBeat >= 0
		if g.MAC == "ac233fc26fb0" && !beat {
			t.Error("gateway ac233fc26fb0 sent a heartbeat but shows none")
		}
		if g.MAC != "ac233fc26fb0" && beat {
			t.Errorf("gateway %s shows a heartbeat it never sent", g.MAC)
		}
	}
}

// A G1-E label prints its MAC uppercase and colon-separated. Typing it into
// the registry that way must still match the lowercase, separator-free MAC
// the gateway actually sends, or the sector silently never resolves.
func TestGatewayMACLabelFormatsMatch(t *testing.T) {
	want := zones[0].MAC
	for _, form := range []string{
		"AC233FC26FB0", "ac:23:3f:c2:6f:b0", "AC-23-3F-C2-6F-B0", "Ac233fC26Fb0",
	} {
		if got := normalizeMAC(form); got != want {
			t.Errorf("normalizeMAC(%q) = %q, want %q", form, got, want)
		}
		if zoneName(normalizeMAC(form)) != zones[0].Name {
			t.Errorf("%q did not resolve to %q", form, zones[0].Name)
		}
	}
}

func TestIndexServesUI(t *testing.T) {
	ts := newTestServer()
	defer ts.Close()

	res, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d", res.StatusCode)
	}
	// Read it all: one Read is not guaranteed to return the whole body, and
	// the page outgrew a fixed buffer once the floor plan went inline.
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read index body: %v", err)
	}
	// Derived from the registry, not hardcoded: a literal list here is what
	// silently rotted last time the zone names changed.
	for _, z := range zones {
		if !strings.Contains(string(body), z.Name) {
			t.Errorf("index page missing zone %q", z.Name)
		}
	}
	if !strings.Contains(string(body), "app.js") {
		t.Error("index page does not load app.js")
	}
}

// The sector overlay is positioned from the normalised geometry in zones, so
// a zone whose rectangle never made it into the page would silently show the
// asset in the wrong place on the map.
func TestIndexPositionsEverySector(t *testing.T) {
	ts := newTestServer()
	defer ts.Close()

	res, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read index body: %v", err)
	}
	for _, z := range zones {
		want := fmt.Sprintf("left:%.3f%%;top:%.3f%%;width:%.3f%%;height:%.3f%%",
			z.X*100, z.Y*100, z.W*100, z.H*100)
		if !strings.Contains(string(body), want) {
			t.Errorf("sector %q missing its overlay geometry (%s)", z.Name, want)
		}
		if !strings.Contains(string(body), `data-gw="`+z.MAC+`"`) {
			t.Errorf("gateway marker for %q (%s) not on the map", z.Name, z.MAC)
		}
	}
}
