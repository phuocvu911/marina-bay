package main

import (
	"math"
	"strings"
)

// Registries for the MVP. Hardcoded on purpose — edit and redeploy.
// The beacon only carries a number; names, sectors and gateway positions live
// here.

// fleetUUID: only iBeacons with this UUID are tracked, so ambient iBeacons
// from phones or other people's beacons in the building can't pollute the
// data. Right now this is the Minew i3 factory UUID; when you give the
// beacons a custom UUID in BeaconSET+, change this one constant.
const fleetUUID = "E2C56DB5-DFFB-48D2-B060-D0F5A71096E0"

// Zone is one sector of the marina: the area a single gateway owns.
//
// Only Name, MAC and the gateway's GPS position (Lat/Lon) are configured by
// hand. Everything the map and the position estimator need is derived from
// Lat/Lon at startup (see gatewayZone below and geo.go), so moving a gateway
// is a one-line coordinate change.
//
// The map is an aerial photo of the HSK (Helsingfors Segelklubb) marina at
// Lauttasaari (static/hsk_aerial_2026.jpg), georeferenced by mapBounds in
// geo.go.
type Zone struct {
	Name string `json:"name"`
	MAC  string `json:"mac"` // gateway MAC, lowercase hex, as sent in the heartbeat

	// Where the gateway is mounted, WGS84 decimal degrees. Read it off a
	// phone map app (long-press while standing at the gateway).
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`

	// Side length, in metres, of the square sector highlight centred on the
	// gateway. 0 means defaultSectorM. Purely visual: zone resolution is
	// loudest-gateway-wins, so the sector is wherever this gateway wins.
	SectorM float64 `json:"-"`

	// Radio calibration. RSSIOffsetDB corrects this receiver's RSSI reading
	// before distance conversion (positive means this gateway reports too low).
	// PathLossN overrides the default environmental path-loss exponent. Leave
	// both at zero until a survey has produced measured values.
	RSSIOffsetDB float64 `json:"-"`
	PathLossN    float64 `json:"-"`

	// Derived from Lat/Lon at startup; don't set by hand.
	//
	// X, Y, W, H: sector rectangle on the map, normalised 0..1 from the
	// top-left. GwX, GwY: gateway marker, same space.
	X   float64 `json:"x"`
	Y   float64 `json:"y"`
	W   float64 `json:"w"`
	H   float64 `json:"h"`
	GwX float64 `json:"gw_x"`
	GwY float64 `json:"gw_y"`

	// Gateway position in map metres (see geo.go), used by the position
	// estimator.
	xM, yM float64
}

const defaultSectorM = 60.0

// zones is one entry per gateway.
//
// Lat/Lon are measured on site. They must be DECIMAL degrees: the on-site
// readings were degrees + decimal minutes (e.g. N 60° 09.088'), converted as
// deg + min/60. The original readings are kept in the comments.
var zones = []Zone{
	// Gateway 1. Blue marker in static/newspots.jpg.
	{Name: "aallonmurtaja", MAC: "AC:23:3F:C2:6F:B0", Lat: 60.150675, Lon: 24.891808},
	// Gateway 2. Red marker in static/newspots.jpg.
	{Name: "kalastus", MAC: "AC:23:3F:C2:6F:AD", Lat: 60.150668, Lon: 24.892601},
	// Gateway 4. N 60° 09.060', E 24° 53.523'
	{Name: "clubhouse etela", MAC: "AC:23:3F:C2:70:D4", Lat: 60.151000, Lon: 24.892050},
	// Gateway 3. Green marker in static/newspots.jpg.
	{Name: "clubhouse pohjoinen", MAC: "AC:23:3F:C2:6F:B8", Lat: 60.150283, Lon: 24.892131},
}

// deriveGeometry fills in a zone's map geometry from its Lat/Lon.
func (z *Zone) deriveGeometry() {
	z.xM, z.yM = latLonToMetres(z.Lat, z.Lon)
	z.GwX, z.GwY = metresToMap(z.xM, z.yM)

	side := z.SectorM
	if side <= 0 {
		side = defaultSectorM
	}
	// Clip the sector square to the map so a gateway near an edge doesn't
	// produce an overlay hanging off the image.
	x0, y0 := metresToMap(z.xM-side/2, z.yM-side/2)
	x1, y1 := metresToMap(z.xM+side/2, z.yM+side/2)
	x0, y0 = math.Max(x0, 0), math.Max(y0, 0)
	x1, y1 = math.Min(x1, 1), math.Min(y1, 1)
	z.X, z.Y = x0, y0
	z.W, z.H = math.Max(x1-x0, 0), math.Max(y1-y0, 0)
}

// normalizeMAC folds a MAC to the form the gateway sends it in: lowercase
// hex, no separators. The MAC printed on a G1-E label is uppercase and
// colon-separated, so without this a correctly-typed registry entry would
// silently never match a heartbeat.
func normalizeMAC(mac string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		case r == ':' || r == '-' || r == '.' || r == ' ':
			return -1
		}
		return r
	}, mac)
}

// gatewayZone indexes zones by normalised gateway MAC. Built once at startup
// so the hot ingest path is a map hit rather than a scan. The stored MACs are
// normalised in place, so the API reports them exactly as they arrive.
var gatewayZone = func() map[string]*Zone {
	m := make(map[string]*Zone, len(zones))
	for i := range zones {
		zones[i].MAC = normalizeMAC(zones[i].MAC)
		zones[i].deriveGeometry()
		m[zones[i].MAC] = &zones[i]
	}
	return m
}()

// assets maps a beacon's minor number to the asset name.
var assets = map[uint16]string{
	1: "cradle",
	2: "trolley",
	3: "bucket",
	4: "nappi",
	5: "nappikakkonen",
}

// assetRadio holds optional beacon-specific calibration. RSSIAt1m overrides
// the iBeacon advertised TxPower for a known asset. Most deployments should
// first collect measurements through /log, then add only values obtained from
// a surveyed one-metre reference rather than guessing them.
type assetRadioCalibration struct {
	RSSIAt1m float64
}

var assetRadio = map[uint16]assetRadioCalibration{
	// Example after surveying a beacon:
	// 1: {RSSIAt1m: -61.5},
}

func calibratedTxPower(minor uint16, advertised float64) float64 {
	if c, ok := assetRadio[minor]; ok && c.RSSIAt1m != 0 {
		return c.RSSIAt1m
	}
	if advertised != 0 {
		return advertised
	}
	return txPowerRef
}

// calibratedRSSI returns the corrected RSSI and the radio-model parameters
// for one gateway reading.
func calibratedRSSI(z *Zone, r *reading) (rssi, ref, exponent float64) {
	rssi, ref, exponent = r.ema, r.txPowerRef, pathLossN
	if ref == 0 {
		ref = txPowerRef
	}
	if z != nil {
		rssi += z.RSSIOffsetDB
		if z.PathLossN > 0 {
			exponent = z.PathLossN
		}
	}
	return rssi, ref, exponent
}

func calibratedDistance(z *Zone, r *reading) float64 {
	rssi, ref, exponent := calibratedRSSI(z, r)
	return rssiToDistanceModel(rssi, ref, exponent)
}

func assetName(minor uint16) string {
	if name, ok := assets[minor]; ok {
		return name
	}
	return ""
}

func zoneName(gatewayMAC string) string {
	if z, ok := gatewayZone[gatewayMAC]; ok {
		return z.Name
	}
	return "unknown gateway " + gatewayMAC
}
