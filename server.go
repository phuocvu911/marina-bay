package main

import (
	"embed"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed templates static
var uiFS embed.FS

// Server carries handler dependencies; no globals beyond the registry maps.
type Server struct {
	tracker *Tracker
	tmpl    *template.Template
	verbose bool
}

// tmplFuncs turn normalised zone geometry into CSS percentages, so the sector
// overlay lines up with the floor plan at whatever size it renders. Doing it
// server-side keeps the map meaningful with JavaScript switched off.
var tmplFuncs = template.FuncMap{
	"sectorStyle": func(z Zone) template.CSS {
		return template.CSS(fmt.Sprintf("left:%.3f%%;top:%.3f%%;width:%.3f%%;height:%.3f%%",
			z.X*100, z.Y*100, z.W*100, z.H*100))
	},
	"gatewayStyle": func(z Zone) template.CSS {
		return template.CSS(fmt.Sprintf("left:%.3f%%;top:%.3f%%", z.GwX*100, z.GwY*100))
	},
}

func NewServer(tracker *Tracker, verbose bool) *Server {
	return &Server{
		tracker: tracker,
		tmpl:    template.Must(template.New("ui").Funcs(tmplFuncs).ParseFS(uiFS, "templates/*.html")),
		verbose: verbose,
	}
}

func (s *Server) Routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /ingest", s.handleIngest)
	mux.HandleFunc("GET /api/assets", s.handleAssets)
	mux.HandleFunc("GET /api/gateways", s.handleGateways)
	mux.HandleFunc("GET /api/version", s.handleVersion)
	mux.HandleFunc("GET /api/log", s.handleLog)
	mux.Handle("GET /log", noCache(http.HandlerFunc(s.handleLogPage)))
	mux.Handle("GET /static/", noCache(http.FileServer(http.FS(uiFS))))
	mux.Handle("GET /{$}", noCache(http.HandlerFunc(s.handleIndex)))
	return mux
}

// noCache makes browsers revalidate the UI on every load. The files are
// embedded, so they carry no modification time and the server sends no
// Last-Modified; without this, a browser may keep serving a stale app.js or
// page from its heuristic cache after a redeploy.
func noCache(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		h.ServeHTTP(w, r)
	})
}

// HTTPServer wraps the routes in a server with timeouts. http.ListenAndServe
// applies none by default, so a client that opens a connection and then stalls
// mid-request holds it open forever; enough of those and the tracker stops
// answering while every gateway is still happily reporting. The read window is
// generous compared with a G1-E batch, and the idle window keeps the UI's 2 s
// polling on one connection rather than reconnecting every time.
func (s *Server) HTTPServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           s.Routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

// maxIngestBytes caps a single POST /ingest body. A gateway batch is a
// heartbeat plus one entry per beacon heard in the last second — tens of
// kilobytes at the very worst — so this is orders of magnitude of headroom
// while still keeping an unauthenticated endpoint from being handed an
// unbounded body to buffer in memory.
const maxIngestBytes = 1 << 20 // 1 MiB

// handleIngest accepts a G1-E payload. It always answers 200 — the gateway
// must keep sending even if we couldn't make sense of one batch — so parse
// errors are logged, never returned.
func (s *Server) handleIngest(w http.ResponseWriter, r *http.Request) {
	defer w.WriteHeader(http.StatusOK)

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxIngestBytes))
	if err != nil {
		log.Printf("ingest: read body: %v", err)
		return
	}
	var entries []rawEntry
	if err := json.Unmarshal(body, &entries); err != nil {
		log.Printf("ingest: bad JSON: %v (body: %.200s)", err, body)
		return
	}

	// The batch's heartbeat entry identifies which gateway sent it.
	gatewayMAC := ""
	for _, e := range entries {
		if e.Gateway != "" {
			gatewayMAC = normalizeMAC(e.Gateway)
			s.tracker.Heartbeat(gatewayMAC)
		}
	}
	if gatewayMAC == "" {
		log.Printf("ingest: batch without gateway heartbeat, dropping %d entries", len(entries))
		return
	}

	for _, e := range entries {
		if e.MAC == "" || e.Raw == "" {
			continue
		}
		adv, err := base64.StdEncoding.DecodeString(e.Raw)
		if err != nil {
			log.Printf("ingest: bad base64 from %s: %v", e.MAC, err)
			continue
		}
		b, ok := parseIBeacon(adv)
		if !ok {
			continue // Eddystone or other non-iBeacon frame
		}
		if !strings.EqualFold(b.UUID, fleetUUID) {
			continue // ambient iBeacon, not ours
		}
		if assetName(b.Minor) == "" {
			continue // fleet beacon, but not in the asset registry — don't track it
		}
		s.tracker.Observe(b.Minor, gatewayMAC, e.RSSI)
		if s.verbose {
			log.Printf("sighting: minor=%d (%s) rssi=%d via %s", b.Minor, assetName(b.Minor), e.RSSI, gatewayMAC)
		}
	}
}

func (s *Server) handleAssets(w http.ResponseWriter, r *http.Request) {
	q := strings.ToLower(r.URL.Query().Get("q"))
	views := s.tracker.Assets()
	out := views[:0]
	for _, v := range views {
		if q == "" || strings.Contains(strings.ToLower(v.Name), q) {
			out = append(out, v)
		}
	}
	writeJSON(w, out)
}

func (s *Server) handleGateways(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.tracker.Gateways())
}

// handleVersion reports which build is running. deploy.sh polls it after a
// restart and refuses to call the deploy done until it matches the commit it
// shipped, so a copy that silently didn't land is a failed deploy rather than
// a puzzling test session.
func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]string{"version": version})
}

// handleLog serves the last logWindow of sightings (beaconlog.go), oldest
// first. ?minor=N limits it to one asset; ?format=csv downloads it as CSV.
func (s *Server) handleLog(w http.ResponseWriter, r *http.Request) {
	var minor uint16
	if m := r.URL.Query().Get("minor"); m != "" {
		n, err := strconv.ParseUint(m, 10, 16)
		if err != nil {
			http.Error(w, "minor must be a number", http.StatusBadRequest)
			return
		}
		minor = uint16(n)
	}
	entries := s.tracker.Log(minor)
	if r.URL.Query().Get("format") != "csv" {
		writeJSON(w, entries)
		return
	}

	name := "beacon-log-" + time.Now().UTC().Format("20060102-150405") + ".csv"
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	cw := csv.NewWriter(w)
	cw.Write([]string{"time_utc", "minor", "asset", "gateway", "gateway_mac", "rssi", "ema", "dist_m", "zone", "pos_gateways", "lat", "lon"})
	for _, e := range entries {
		lat, lon, n := "", "", ""
		if e.HasPos {
			lat = strconv.FormatFloat(e.Lat, 'f', 7, 64)
			lon = strconv.FormatFloat(e.Lon, 'f', 7, 64)
			n = strconv.Itoa(e.PosGateways)
		}
		cw.Write([]string{
			e.Time.UTC().Format("2006-01-02T15:04:05.000Z"),
			strconv.Itoa(int(e.Minor)), e.Asset, e.Gateway, e.GatewayMAC,
			strconv.Itoa(e.RSSI),
			strconv.FormatFloat(e.EMA, 'f', 1, 64),
			strconv.FormatFloat(e.DistM, 'f', 1, 64),
			e.Zone, n, lat, lon,
		})
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		log.Printf("write csv: %v", err)
	}
}

func (s *Server) handleLogPage(w http.ResponseWriter, r *http.Request) {
	if err := s.tmpl.ExecuteTemplate(w, "log.html", map[string]any{
		"Assets":     sortedAssets(),
		"Zones":      zones,
		"WindowMins": int(logWindow.Minutes()),
	}); err != nil {
		log.Printf("render log: %v", err)
	}
}

// sortedAssets is the asset registry as a list, by minor, for the log page's
// filter.
func sortedAssets() []struct {
	Minor uint16
	Name  string
} {
	out := make([]struct {
		Minor uint16
		Name  string
	}, 0, len(assets))
	for m, n := range assets {
		out = append(out, struct {
			Minor uint16
			Name  string
		}{m, n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Minor < out[j].Minor })
	return out
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if err := s.tmpl.ExecuteTemplate(w, "index.html", map[string]any{"Zones": zones}); err != nil {
		log.Printf("render index: %v", err)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("write json: %v", err)
	}
}
