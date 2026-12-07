package main

import (
	"flag"
	"log"
	"os"
)

// version identifies the build. deploy.sh stamps it with the commit it built
// from via -ldflags "-X main.version=..."; a plain `go build` leaves it as
// "dev". It is logged at startup and served at GET /api/version, so the
// running server can always be asked which commit it is, rather than assumed.
//
// This exists because the opposite happened: a prebuilt binary committed to
// the repository kept being deployed in place of the checked-out branch, and
// two test sessions were spent measuring code that was not running.
var version = "dev"

func main() {
	defaultAddr := os.Getenv("LISTEN_ADDR")
	if defaultAddr == "" {
		defaultAddr = ":8080"
	}
	addr := flag.String("addr", defaultAddr, "listen address (or set LISTEN_ADDR)")
	verbose := flag.Bool("verbose", false, "log every beacon sighting")
	showVersion := flag.Bool("version", false, "print the build version and exit")
	flag.Parse()

	if *showVersion {
		// Lets the deploy script check the artifact before shipping it, and
		// anyone on the box check the file without restarting the service.
		os.Stdout.WriteString(version + "\n")
		return
	}

	srv := NewServer(NewTracker(), *verbose).HTTPServer(*addr)

	log.Printf("asset tracker %s listening on %s (POST /ingest, GET /, GET /api/assets, GET /api/version)",
		version, *addr)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}
