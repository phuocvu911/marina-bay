package main

import (
	"encoding/csv"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestLogRecordsSightings(t *testing.T) {
	tr, now := newTestTracker()
	ax, ay := gwM(gwA)
	pointX, pointY := ax+1.1, ay
	tr.Observe(1, gwA, rssiForMapPoint(pointX, pointY, gwA))
	*now = now.Add(time.Second)
	tr.Observe(2, gwB, -70)

	all := tr.Log(0)
	if len(all) != 2 {
		t.Fatalf("log has %d entries, want 2", len(all))
	}
	e := all[0]
	if e.Minor != 1 || e.Asset != "cradle" || e.Gateway != "aallonmurtaja" || e.GatewayMAC != gwA || e.RSSI != -60 {
		t.Errorf("first entry = %+v, want cradle via aallonmurtaja at -60", e)
	}
	if e.EMA != -60 || e.Zone != "aallonmurtaja" || e.HasPos || e.PosGateways != 1 {
		t.Errorf("first entry state = ema %v zone %q has_pos %v gateways %d, want -60, aallonmurtaja, 1 gateway and no position",
			e.EMA, e.Zone, e.HasPos, e.PosGateways)
	}
	// With a third gateway, the sighting carries a position.
	*now = now.Add(100 * time.Millisecond)
	tr.Observe(1, gwB, rssiForMapPoint(pointX, pointY, gwB))
	*now = now.Add(100 * time.Millisecond)
	tr.Observe(1, gwC, rssiForMapPoint(pointX, pointY, gwC))
	if last := tr.Log(1); !last[len(last)-1].HasPos || last[len(last)-1].PosGateways != 3 {
		t.Errorf("3rd gateway entry = %+v, want a position from 3 gateways", last[len(last)-1])
	}
	if only := tr.Log(2); len(only) != 1 || only[0].Minor != 2 {
		t.Errorf("Log(2) = %+v, want just the trolley sighting", only)
	}
}

func TestLogDropsEntriesOlderThanWindow(t *testing.T) {
	tr, now := newTestTracker()
	tr.Observe(1, gwA, -60)
	*now = now.Add(logWindow - time.Second)
	tr.Observe(1, gwA, -61)
	if n := len(tr.Log(0)); n != 2 {
		t.Fatalf("inside the window: %d entries, want 2", n)
	}
	*now = now.Add(2 * time.Second) // first sighting is now logWindow+1s old
	if got := tr.Log(0); len(got) != 1 || got[0].RSSI != -61 {
		t.Errorf("after the window: %+v, want only the -61 sighting", got)
	}
	*now = now.Add(logWindow)
	if n := len(tr.Log(0)); n != 0 {
		t.Errorf("long after: %d entries, want 0", n)
	}
}

func TestLogCSVDownload(t *testing.T) {
	ts := newTestServer()
	defer ts.Close()
	batch := strings.Replace(sampleBatch, "AgEGGv9MAAIV4sVttd/7SNKwYND1pxCW4AAAAADF", ibeaconRaw(t, fleetUUID, 1, 1, -59), 1)
	res, err := http.Post(ts.URL+"/ingest", "application/json", strings.NewReader(batch))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	res, err = http.Get(ts.URL + "/api/log?format=csv&minor=1")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Errorf("Content-Type = %q, want text/csv", ct)
	}
	if cd := res.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Errorf("Content-Disposition = %q, want an attachment", cd)
	}
	rows, err := csv.NewReader(res.Body).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0][0] != "time_utc" || rows[1][2] != "cradle" || rows[1][5] != "-35" {
		t.Errorf("csv = %v, want a header and one cradle row at -35", rows)
	}
}

func TestLogBadMinor(t *testing.T) {
	ts := newTestServer()
	defer ts.Close()
	res, err := http.Get(ts.URL + "/api/log?minor=abc")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", res.StatusCode)
	}
}

func TestLogPageServes(t *testing.T) {
	ts := newTestServer()
	defer ts.Close()
	res, err := http.Get(ts.URL + "/log")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), "Beacon log") || !strings.Contains(string(body), "cradle (minor 1)") {
		t.Errorf("GET /log = %d, want the log page listing the assets", res.StatusCode)
	}
}
