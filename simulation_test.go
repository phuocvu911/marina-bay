package main

// Filter simulation: walks a simulated beacon around the marina, generates
// the RSSI each gateway would report, feeds it through the real Tracker
// (RSSI EMA -> rawPosition -> robust filter) on a fake clock, and writes the
// result for tools/sim/index.html to play back over the aerial photo.
//
// Only runs when asked:
//
//	SIM_OUT=tools/sim/data.js go test -run TestSimulation .

import (
	"encoding/json"
	"math"
	"math/rand"
	"os"
	"testing"
	"time"
)

// The simulated world. Deliberately not the server's own path-loss model
// (txPowerRef/pathLossN): real radio never matches the model the server
// assumes, and the mismatch is part of what the filters have to live with.
const (
	simTxPower    = -59.0 // RSSI at 1 m
	simPathLossN  = 2.2   // the server assumes 2.5
	simNoiseDB    = 4.0   // per-reading RSSI noise, std dev
	simFloorDBm   = -95.0 // gateway can't hear anything quieter
	simLossProb   = 0.25  // chance a gateway misses a report it could hear
	simReportHz   = 1.0   // each gateway reports once a second
	simWalkMS     = 1.2   // walking speed
	simSeed       = 7
	simFrameEvery = 250 * time.Millisecond
)

// Waypoints in map metres (geo.go): x east, y south from the map's top-left.
// Each leg walks to the point, then waits there for holdS seconds.
var simRoute = []struct {
	x, y, holdS float64
	label       string
}{
	{300, 550, 60, "standing in the boat yard"},
	{268, 554, 0, "walking west"},
	{284, 600, 45, "walking south down the quay road, then standing"},
	{300, 612, 40, "walking east into the yard, then standing"},
}

type simGateway struct {
	Name string  `json:"name"`
	X    float64 `json:"x"` // normalised map coordinates
	Y    float64 `json:"y"`
}

type simRaw struct {
	T float64 `json:"t"`
	X float64 `json:"x"`
	Y float64 `json:"y"`
	N int     `json:"n"` // gateways the raw point came from
}

type simFrame struct {
	T       float64 `json:"t"`
	TrueX   float64 `json:"tx"`
	TrueY   float64 `json:"ty"`
	RawX    float64 `json:"rx"`
	RawY    float64 `json:"ry"`
	HasRaw  bool    `json:"hr"`
	N       int     `json:"n"`
	RobX    float64 `json:"fx"`
	RobY    float64 `json:"fy"`
	HasRob  bool    `json:"hf"`
	ErrRaw  float64 `json:"er"` // metres
	ErrRob  float64 `json:"ef"` // metres
	Phase   string  `json:"phase"`
	Hearing []int   `json:"rssi"` // smoothed RSSI per gateway, 0 = not fresh
}

type simOutput struct {
	Gateways []simGateway      `json:"gateways"`
	Raw      []simRaw          `json:"raw"`
	Frames   []simFrame        `json:"frames"`
	Params   map[string]string `json:"params"`
	MapW     float64           `json:"map_w_m"`
	MapH     float64           `json:"map_h_m"`
}

// simTruth returns the beacon's true position and what it's doing at t.
func simTruth(t float64) (x, y float64, phase string) {
	x, y = simRoute[0].x, simRoute[0].y
	clock := 0.0
	if t < simRoute[0].holdS {
		return x, y, simRoute[0].label
	}
	clock = simRoute[0].holdS
	for _, wp := range simRoute[1:] {
		walk := math.Hypot(wp.x-x, wp.y-y) / simWalkMS
		if t < clock+walk {
			f := (t - clock) / walk
			return x + f*(wp.x-x), y + f*(wp.y-y), wp.label
		}
		clock += walk
		x, y = wp.x, wp.y
		if t < clock+wp.holdS {
			return x, y, wp.label
		}
		clock += wp.holdS
	}
	return x, y, "done"
}

func simDuration() float64 {
	total, x, y := simRoute[0].holdS, simRoute[0].x, simRoute[0].y
	for _, wp := range simRoute[1:] {
		total += math.Hypot(wp.x-x, wp.y-y)/simWalkMS + wp.holdS
		x, y = wp.x, wp.y
	}
	return total
}

func TestSimulation(t *testing.T) {
	out := os.Getenv("SIM_OUT")
	if out == "" {
		t.Skip("set SIM_OUT=<file> to run the filter simulation")
	}
	rng := rand.New(rand.NewSource(simSeed))
	tr, now := newTestTracker()
	start := *now
	const minor = 1

	res := simOutput{
		MapW: mapWidthM, MapH: mapHeightM,
		Params: map[string]string{
			"world path loss":   "n = 2.2 (server assumes 2.5)",
			"RSSI noise":        "±4 dB (std dev)",
			"gateway floor":     "-95 dBm",
			"missed reports":    "25%",
			"report rate":       "1 per second per gateway",
			"walking speed":     "1.2 m/s",
			"RSSI EMA alpha":    jsonFloat(posEMAAlpha),
			"fresh window (s)":  jsonFloat(posFreshWindow.Seconds()),
			"robust median":     jsonFloat(robustMedianN),
			"gate slack (m)":    jsonFloat(gateSlackM),
			"One Euro min (Hz)": jsonFloat(euroMinCutoffHz),
		},
	}
	for _, z := range zones {
		res.Gateways = append(res.Gateways, simGateway{z.Name, z.GwX, z.GwY})
	}

	dur := simDuration()
	report := time.Duration(float64(time.Second) / simReportHz)
	// Gateways report on staggered clocks, as real ones do.
	next := make([]time.Duration, len(zones))
	for i := range zones {
		next[i] = time.Duration(i) * report / time.Duration(len(zones))
	}
	nextFrame := time.Duration(0)

	for elapsed := time.Duration(0); elapsed.Seconds() <= dur; elapsed += 50 * time.Millisecond {
		*now = start.Add(elapsed)
		tx, ty, phase := simTruth(elapsed.Seconds())

		for i, z := range zones {
			if elapsed < next[i] {
				continue
			}
			next[i] += report
			d := math.Max(math.Hypot(tx-z.xM, ty-z.yM), 0.5)
			rssi := simTxPower - 10*simPathLossN*math.Log10(d) + rng.NormFloat64()*simNoiseDB
			if rssi < simFloorDBm || rng.Float64() < simLossProb {
				continue
			}
			tr.Observe(minor, z.MAC, int(math.Round(rssi)))
			a := tr.tracks[minor]
			if x, y, n, ok := rawPosition(a.readings, *now); ok {
				mx, my := metresToMap(x, y)
				res.Raw = append(res.Raw, simRaw{round3(elapsed.Seconds()), mx, my, n})
			}
		}

		if elapsed < nextFrame {
			continue
		}
		nextFrame += simFrameEvery
		f := simFrame{T: round3(elapsed.Seconds()), Phase: phase}
		f.TrueX, f.TrueY = metresToMap(tx, ty)
		if a := tr.tracks[minor]; a != nil {
			for _, z := range zones {
				r := a.readings[z.MAC]
				if r != nil && now.Sub(r.lastSeen) <= posFreshWindow {
					f.Hearing = append(f.Hearing, int(math.Round(r.posEMA)))
				} else {
					f.Hearing = append(f.Hearing, 0)
				}
			}
			if x, y, n, ok := rawPosition(a.readings, *now); ok {
				f.RawX, f.RawY = metresToMap(x, y)
				f.HasRaw, f.N = true, n
				f.ErrRaw = round3(math.Hypot(x-tx, y-ty))
			}
			// Same rule as the map: only drawn while 3+ gateways hear it.
			if a.robust.ok && len(freshAnchors(a.readings, *now)) >= minPosGateways {
				x, y := a.robust.position()
				f.RobX, f.RobY = metresToMap(x, y)
				f.HasRob = true
				f.ErrRob = round3(math.Hypot(x-tx, y-ty))
			}
		}
		res.Frames = append(res.Frames, f)
	}

	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	js := append([]byte("// Generated by simulation_test.go (SIM_OUT=... go test -run TestSimulation). Do not edit.\nwindow.SIM = "), b...)
	js = append(js, ";\n"...)
	if err := os.WriteFile(out, js, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %d frames, %d raw points over %.0f s to %s", len(res.Frames), len(res.Raw), dur, out)
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }

func jsonFloat(v float64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
