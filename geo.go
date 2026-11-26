package main

import "math"

// Map georeferencing. The map image (static/hsk_aerial_2026.jpg, see its
// .json sidecar) was fetched from the City of Helsinki WMS for exactly this
// WGS84 box in EPSG:4326, so pixel position is linear in lat/lon: no
// projection maths needed to place a coordinate on it.
//
// Position estimation works in metres, not lat/lon or 0..1 map units, because
// rssiToDistance returns metres. Metres here are a local flat-earth grid with
// its origin at the map's top-left corner, x pointing east and y pointing
// south (the same orientation as the image). Over a ~0.5 km marina the
// curvature error of treating lat/lon as a flat grid is millimetres.
var mapBounds = struct{ North, South, West, East float64 }{
	North: 60.1558,
	South: 60.1490,
	West:  24.8870,
	East:  24.8965,
}

const earthRadiusM = 6371008.8 // mean Earth radius

var (
	metresPerDegLat = earthRadiusM * math.Pi / 180
	metresPerDegLon = metresPerDegLat * math.Cos((mapBounds.North+mapBounds.South)/2*math.Pi/180)

	mapWidthM  = (mapBounds.East - mapBounds.West) * metresPerDegLon
	mapHeightM = (mapBounds.North - mapBounds.South) * metresPerDegLat
)

// latLonToMetres converts a WGS84 coordinate to metres east (x) and south (y)
// of the map's top-left corner.
func latLonToMetres(lat, lon float64) (x, y float64) {
	return (lon - mapBounds.West) * metresPerDegLon, (mapBounds.North - lat) * metresPerDegLat
}

// metresToLatLon is latLonToMetres' inverse.
func metresToLatLon(x, y float64) (lat, lon float64) {
	return mapBounds.North - y/metresPerDegLat, mapBounds.West + x/metresPerDegLon
}

// metresToMap converts map metres to the normalised 0..1 map space the UI
// positions things in (0,0 = top-left of the image, 1,1 = bottom-right).
func metresToMap(x, y float64) (nx, ny float64) {
	return x / mapWidthM, y / mapHeightM
}
