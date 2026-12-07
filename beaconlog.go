package main

import (
	"math"
	"time"
)

// Beacon log: every sighting of a registered asset from the last logWindow,
// kept in memory for inspection (GET /log, GET /api/log). Older entries are
// dropped as new ones arrive, and the log is empty after a restart; it's a
// diagnostic tool, not storage.
//
// Size: one entry per sighting per gateway, roughly 1/s each, so 4 gateways
// x 10 beacons x 300 s = 12,000 entries of ~150 bytes: a couple of MB at most.
const logWindow = 5 * time.Minute

// LogEntry is one sighting, with the tracker's state right after it was
// processed.
type LogEntry struct {
	Time       time.Time `json:"time"`        // server receipt time
	ObservedAt time.Time `json:"observed_at"` // gateway time when verified, else receipt time
	Minor      uint16    `json:"minor"`
	Asset      string    `json:"asset"`
	Gateway    string    `json:"gateway"`     // zone name, or the MAC if unregistered
	GatewayMAC string    `json:"gateway_mac"` //
	RSSI       int       `json:"rssi"`        // raw, as the gateway reported it
	EMA        float64   `json:"ema"`         // this gateway's smoothed RSSI after this sighting
	DistM      float64   `json:"dist_m"`      // distance the server reads from EMA (rssiToDistance)
	RSSIAt1m   float64   `json:"rssi_at_1m"`  // reference used for this conversion
	PathLossN  float64   `json:"path_loss_n"` // exponent used for this conversion
	Zone       string    `json:"zone"`        // sector the asset is resolved to after this sighting

	// Position after this sighting: how many gateways heard the asset, and
	// the robust filter's output. HasPos is false when fewer than
	// minPosGateways did (no position is drawn then).
	PosGateways int     `json:"pos_gateways"`
	Lat         float64 `json:"lat"`
	Lon         float64 `json:"lon"`
	HasPos      bool    `json:"has_pos"`
}

// beaconLog is a time-windowed list of entries, oldest first. Not safe for
// concurrent use on its own: the Tracker's mutex guards it.
type beaconLog struct {
	entries []LogEntry
}

func (l *beaconLog) add(e LogEntry) {
	l.entries = append(l.entries, e)
	l.prune(e.Time)
}

// prune drops entries older than logWindow before now.
func (l *beaconLog) prune(now time.Time) {
	cut := 0
	for cut < len(l.entries) && now.Sub(l.entries[cut].Time) > logWindow {
		cut++
	}
	if cut == 0 {
		return
	}
	// Copy down rather than reslicing, so the backing array doesn't keep
	// growing at the front forever.
	n := copy(l.entries, l.entries[cut:])
	clear(l.entries[n:])
	l.entries = l.entries[:n]
}

// logSighting appends one entry for asset a's sighting by gatewayMAC.
// Called from Observe with the lock held, after the zone and position have
// been updated.
func (t *Tracker) logSighting(a *assetTrack, gatewayMAC string, rssi int, now time.Time) {
	e := LogEntry{
		Time:       now,
		Minor:      a.minor,
		Asset:      assetName(a.minor),
		Gateway:    gatewayMAC,
		GatewayMAC: gatewayMAC,
		RSSI:       rssi,
	}
	if a.zoneGW != "" {
		e.Zone = zoneName(a.zoneGW)
	}
	if z := gatewayZone[gatewayMAC]; z != nil {
		e.Gateway = z.Name
	}
	if r := a.readings[gatewayMAC]; r != nil {
		e.ObservedAt = r.sampleAt
		e.EMA = math.Round(r.ema*10) / 10
		rssi, ref, exponent := calibratedRSSI(gatewayZone[gatewayMAC], r)
		e.RSSIAt1m = ref
		e.PathLossN = exponent
		e.DistM = math.Round(rssiToDistanceModel(rssi, ref, exponent)*10) / 10
	}
	e.PosGateways = a.posGateways
	if a.robust.ok && a.posGateways >= minPosGateways && a.posAt.Equal(now) {
		x, y := a.robust.position()
		e.Lat, e.Lon = metresToLatLon(x, y)
		e.HasPos = true
	}
	t.log.add(e)
}

// Log returns a copy of the last logWindow of sightings, oldest first. If
// minor is non-zero, only that asset's.
func (t *Tracker) Log(minor uint16) []LogEntry {
	t.mu.Lock() // prune writes
	defer t.mu.Unlock()
	t.log.prune(t.now())
	out := make([]LogEntry, 0, len(t.log.entries))
	for _, e := range t.log.entries {
		if minor == 0 || e.Minor == minor {
			out = append(out, e)
		}
	}
	return out
}
